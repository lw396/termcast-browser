package attach

import (
	"context"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/ssh"
	"github.com/lw396/termcast-browser/internal/transport"
)

type quicUpgradeParams struct {
	sw         *transport.SwitchableSession
	offer      *protocol.QUICBootstrap
	host       string
	timeout    time.Duration
	onUpgraded func()
}

func runQUICHotUpgrade(ctx context.Context, params quicUpgradeParams) {
	var resolveAddrs func(context.Context) []string
	if params.offer != nil && params.offer.Port > 0 && params.host != "" {
		host, port := params.host, params.offer.Port
		resolveAddrs = func(resolveCtx context.Context) []string {
			return ssh.ResolveHostAddrs(resolveCtx, host, port)
		}
	}
	transport.UpgradeSessionToQUIC(ctx, transport.QUICUpgradeConfig{
		Session:      params.sw,
		Offer:        params.offer,
		DialTimeout:  params.timeout,
		ResolveAddrs: resolveAddrs,
		OnUpgraded:   params.onUpgraded,
	})
}
