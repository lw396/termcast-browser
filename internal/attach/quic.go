package attach

import (
	"bufio"
	"cmp"
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	defaultQUICDialTimeout = 300 * time.Millisecond
	quicCommitTimeout      = 2 * time.Second
)

type quicUpgradeParams struct {
	sw      *transport.SwitchableSession
	offer   *protocol.QUICBootstrap
	host    string
	timeout time.Duration
}

func runQUICHotUpgrade(ctx context.Context, params quicUpgradeParams) {
	if params.sw == nil || params.offer == nil {
		return
	}
	if params.offer.SPKISHA256 == "" || params.offer.Token == "" {
		return
	}

	timeout := cmp.Or(params.timeout, defaultQUICDialTimeout)
	winner := raceQUICCandidates(ctx, params.offer, params.host, timeout)
	if winner == nil {
		return
	}

	pending, err := params.sw.BeginUpgrade()
	if err != nil {
		winner.Abort()
		return
	}

	commitCtx, commitCancel := context.WithTimeout(ctx, quicCommitTimeout)
	quicSess, err := winner.Commit(commitCtx)
	commitCancel()
	if err != nil {
		pending.Abort()
		return
	}

	_ = pending.Commit(quicSess)
}

func raceQUICCandidates(
	ctx context.Context,
	offer *protocol.QUICBootstrap,
	sshHost string,
	timeout time.Duration,
) *transport.PendingQUICDial {
	raceCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	racer := &quicCandidateRacer{
		offer:    offer,
		seen:     make(map[string]struct{}),
		winnerCh: make(chan *transport.PendingQUICDial, 1),
	}
	for _, addr := range offer.Addrs {
		racer.spawn(raceCtx, addr)
	}
	if offer.Port > 0 && sshHost != "" {
		racer.wg.Go(func() {
			for _, addr := range resolveSSHHostQUICAddrs(raceCtx, sshHost, offer.Port) {
				racer.spawn(raceCtx, addr)
			}
		})
	}
	return racer.awaitWinner(raceCtx, cancel)
}

type quicCandidateRacer struct {
	offer    *protocol.QUICBootstrap
	seenMu   sync.Mutex
	seen     map[string]struct{}
	winnerCh chan *transport.PendingQUICDial
	wg       sync.WaitGroup
}

func (r *quicCandidateRacer) spawn(ctx context.Context, addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	r.seenMu.Lock()
	if _, dup := r.seen[addr]; dup {
		r.seenMu.Unlock()
		return
	}
	r.seen[addr] = struct{}{}
	r.seenMu.Unlock()

	r.wg.Go(func() {
		pending, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
			Addr:       addr,
			SPKISHA256: r.offer.SPKISHA256,
			Token:      r.offer.Token,
		})
		if err != nil {
			return
		}
		select {
		case r.winnerCh <- pending:
		default:
			pending.Abort()
		}
	})
}

func (r *quicCandidateRacer) awaitWinner(raceCtx context.Context, cancel context.CancelFunc) *transport.PendingQUICDial {
	allDone := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(allDone)
	}()

	var winner *transport.PendingQUICDial
	select {
	case winner = <-r.winnerCh:
		cancel()
	case <-allDone:
		select {
		case winner = <-r.winnerCh:
		default:
		}
	case <-raceCtx.Done():
	}

	<-allDone
	for {
		select {
		case extra := <-r.winnerCh:
			if winner == nil {
				winner = extra
				continue
			}
			extra.Abort()
		default:
			return winner
		}
	}
}

func resolveSSHHostQUICAddrs(ctx context.Context, sshHost string, port int) []string {
	hostname := extractSSHHostname(sshHost)
	if hostname == "" || port <= 0 {
		return nil
	}
	portStr := strconv.Itoa(port)

	if ip, err := netip.ParseAddr(hostname); err == nil {
		return []string{net.JoinHostPort(ip.Unmap().String(), portStr)}
	}

	if configured := lookupSSHConfigHostName(hostname); configured != "" {
		hostname = configured
		if ip, err := netip.ParseAddr(hostname); err == nil {
			return []string{net.JoinHostPort(ip.Unmap().String(), portStr)}
		}
	}

	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", hostname)
	if err != nil || len(ips) == 0 {
		return nil
	}
	addrs := make([]string, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, net.JoinHostPort(ip.Unmap().String(), portStr))
	}
	return addrs
}

func extractSSHHostname(target string) string {
	host := strings.TrimSpace(target)
	if host == "" {
		return ""
	}
	if _, after, ok := strings.Cut(host, "@"); ok {
		host = after
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

func lookupSSHConfigHostName(alias string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		return ""
	}
	defer f.Close()

	matched := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.ToLower(fields[0])
		if key == "host" {
			matched = matchSSHHostPatterns(alias, fields[1:])
			continue
		}
		if matched && key == "hostname" {
			return fields[1]
		}
	}
	return ""
}

func matchSSHHostPatterns(alias string, patterns []string) bool {
	matched := false
	for _, pat := range patterns {
		if negated, ok := strings.CutPrefix(pat, "!"); ok {
			if ok, _ := filepath.Match(negated, alias); ok {
				return false
			}
			continue
		}
		if ok, _ := filepath.Match(pat, alias); ok {
			matched = true
		}
	}
	return matched
}
