package serve

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
	"github.com/quic-go/quic-go"
)

const (
	DefaultQUICAddr     = ":9223"
	QUICAddrOff         = "off"
	defaultQUICTokenTTL = 10 * time.Second
	quicAuthTimeout     = 2 * time.Second
	quicTokenBytes      = 32
)

type quicTokenEntry struct {
	target    *activeSession
	expiresAt time.Time
}

type quicServer struct {
	pc        net.PacketConn
	listener  *quic.Listener
	cert      transport.QUICCertificate
	boundAddr *net.UDPAddr
	tokenTTL  time.Duration
	closeOnce sync.Once

	mu     sync.Mutex
	tokens map[string]quicTokenEntry
}

func startQUICServer(addr string, tokenTTL time.Duration) (*quicServer, error) {
	trimmed := strings.TrimSpace(addr)
	if strings.EqualFold(trimmed, QUICAddrOff) {
		return nil, nil
	}

	pc, err := listenQUICPacketConn(trimmed)
	if err != nil {
		return nil, err
	}

	cert, err := transport.GenerateQUICCertificate()
	if err != nil {
		_ = pc.Close()
		return nil, err
	}

	listener, err := quic.Listen(pc, transport.ServerQUICTLSConfig(cert.TLSCert), transport.DefaultQUICConfig())
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("listen quic: %w", err)
	}

	udpAddr, _ := pc.LocalAddr().(*net.UDPAddr)
	return &quicServer{
		pc:        pc,
		listener:  listener,
		cert:      cert,
		boundAddr: udpAddr,
		tokenTTL:  cmp.Or(tokenTTL, defaultQUICTokenTTL),
		tokens:    make(map[string]quicTokenEntry),
	}, nil
}

func listenQUICPacketConn(addr string) (net.PacketConn, error) {
	if addr != "" {
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return nil, fmt.Errorf("listen quic udp %s: %w", addr, err)
		}
		return pc, nil
	}
	if pc, err := net.ListenPacket("udp", DefaultQUICAddr); err == nil {
		return pc, nil
	}
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return nil, fmt.Errorf("listen quic udp fallback :0: %w", err)
	}
	return pc, nil
}

func (q *quicServer) Addr() string {
	if q == nil || q.boundAddr == nil {
		return ""
	}
	return q.boundAddr.String()
}

func (q *quicServer) Close() error {
	if q == nil {
		return nil
	}
	var closeErr error
	q.closeOnce.Do(func() {
		if q.listener != nil {
			closeErr = q.listener.Close()
		}
		if q.pc != nil {
			_ = q.pc.Close()
		}
	})
	return closeErr
}

func (q *quicServer) IssueBootstrap(target *activeSession, sshConnection string) *protocol.QUICBootstrap {
	if q == nil || target == nil {
		return nil
	}
	token, err := generateQUICToken()
	if err != nil {
		return nil
	}

	now := time.Now()
	q.mu.Lock()
	q.pruneExpiredLocked(now)
	q.tokens[token] = quicTokenEntry{
		target:    target,
		expiresAt: now.Add(q.tokenTTL),
	}
	q.mu.Unlock()

	effectiveSSH := cmp.Or(strings.TrimSpace(sshConnection), os.Getenv("SSH_CONNECTION"))
	addrs, port := collectQUICCandidateAddrs(q.boundAddr, effectiveSSH)
	return &protocol.QUICBootstrap{
		Addrs:      addrs,
		Port:       port,
		SPKISHA256: q.cert.SPKISHA256,
		Token:      token,
	}
}

func (q *quicServer) RevokeSession(target *activeSession) {
	if q == nil || target == nil {
		return
	}
	q.mu.Lock()
	for k, entry := range q.tokens {
		if entry.target == target {
			delete(q.tokens, k)
		}
	}
	q.mu.Unlock()
}

func (q *quicServer) ClaimToken(token string) (*activeSession, error) {
	if q == nil || token == "" {
		return nil, errors.New("invalid or expired quic token")
	}

	now := time.Now()
	q.mu.Lock()
	defer q.mu.Unlock()

	q.pruneExpiredLocked(now)
	var matchedKey string
	var matched quicTokenEntry
	tokenBytes := []byte(token)
	for k, entry := range q.tokens {
		if subtle.ConstantTimeCompare([]byte(k), tokenBytes) == 1 {
			matchedKey = k
			matched = entry
		}
	}
	if matchedKey == "" {
		return nil, errors.New("invalid or expired quic token")
	}
	delete(q.tokens, matchedKey)
	return matched.target, nil
}

func (q *quicServer) pruneExpiredLocked(now time.Time) {
	for k, entry := range q.tokens {
		if !now.Before(entry.expiresAt) {
			delete(q.tokens, k)
		}
	}
}

type quicUpgradeCallbacks struct {
	prepare func(context.Context, *activeSession) error
	begin   func(*activeSession) (*transport.PendingUpgrade, error)
	commit  func(*activeSession, *transport.PendingUpgrade, *transport.QUICSession) error
}

func (q *quicServer) Serve(ctx context.Context, callbacks quicUpgradeCallbacks) {
	if q == nil {
		return
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := q.listener.Accept(ctx)
		if err != nil {
			return
		}
		wg.Go(func() { q.handleConn(ctx, conn, callbacks) })
	}
}

func (q *quicServer) handleConn(ctx context.Context, conn *quic.Conn, callbacks quicUpgradeCallbacks) {
	authCtx, cancel := context.WithTimeout(ctx, quicAuthTimeout)
	defer cancel()

	_ = transport.AcceptQUICAuth(authCtx, conn, func(token string) (transport.QUICUpgradeHooks, error) {
		target, err := q.ClaimToken(token)
		if err != nil {
			return transport.QUICUpgradeHooks{}, err
		}
		if err := callbacks.prepare(authCtx, target); err != nil {
			return transport.QUICUpgradeHooks{}, err
		}

		var pending *transport.PendingUpgrade
		return transport.QUICUpgradeHooks{
			BeforeCommit: func() error {
				var beginErr error
				pending, beginErr = callbacks.begin(target)
				return beginErr
			},
			Commit: func(sess *transport.QUICSession) error {
				return callbacks.commit(target, pending, sess)
			},
			Abort: func() {
				if pending != nil {
					pending.Abort()
				}
			},
		}, nil
	})
}

func generateQUICToken() (string, error) {
	buf := make([]byte, quicTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func collectQUICCandidateAddrs(bound *net.UDPAddr, sshConnectionEnv string) ([]string, int) {
	if bound == nil || bound.Port <= 0 {
		return nil, 0
	}
	portStr := strconv.Itoa(bound.Port)

	if bound.IP != nil && !bound.IP.IsUnspecified() {
		return []string{net.JoinHostPort(bound.IP.String(), portStr)}, bound.Port
	}

	var addrs []string
	addUnique := func(ip netip.Addr) {
		if !ip.IsValid() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
			return
		}
		addr := net.JoinHostPort(ip.Unmap().String(), portStr)
		if !slices.Contains(addrs, addr) {
			addrs = append(addrs, addr)
		}
	}

	if sshIP, ok := parseSSHConnectionServerIP(sshConnectionEnv); ok {
		addUnique(sshIP)
	}

	v4s, v6s := collectInterfaceIPs()
	for _, ip := range v4s {
		addUnique(ip)
	}
	for _, ip := range v6s {
		addUnique(ip)
	}
	return addrs, bound.Port
}

func parseSSHConnectionServerIP(env string) (netip.Addr, bool) {
	fields := strings.Fields(env)
	if len(fields) < 3 {
		return netip.Addr{}, false
	}
	ip, err := netip.ParseAddr(fields[2])
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

func collectInterfaceIPs() ([]netip.Addr, []netip.Addr) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil
	}

	var v4s, v6s []netip.Addr
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		ifAddrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range ifAddrs {
			ip, ok := interfaceAddrToIP(a)
			if !ok {
				continue
			}
			if ip.Is4() {
				v4s = append(v4s, ip)
			} else {
				v6s = append(v6s, ip)
			}
		}
	}
	return v4s, v6s
}

func interfaceAddrToIP(a net.Addr) (netip.Addr, bool) {
	var rawIP net.IP
	switch v := a.(type) {
	case *net.IPNet:
		rawIP = v.IP
	case *net.IPAddr:
		rawIP = v.IP
	default:
		return netip.Addr{}, false
	}
	ip, ok := netip.AddrFromSlice(rawIP)
	if !ok {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}
