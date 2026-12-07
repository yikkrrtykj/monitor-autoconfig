package app

import (
	"context"
	"strconv"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/dhcp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-D F01: operator diagnostics read the active configuration at
// request time (no runtime reload); secrets are opened server-side only.

// dhcpProvider returns ws's DHCP source with its secrets opened.
func (a *App) dhcpProvider(ctx context.Context, ws string) (dhcp.Config, string, error) {
	agg, rev, err := a.ConfigSvc.ActiveSealed(ctx, ws)
	if err != nil {
		return dhcp.Config{}, "", err
	}
	src := agg.Diagnostics.DHCP
	cfg := dhcp.Config{Kind: src.Kind, Address: src.Address, Port: src.Port, URL: src.URL, RefreshSeconds: src.RefreshSeconds,
		Credentials: dhcp.Credentials{Username: src.Username}}
	if cfg.Kind == "" {
		return cfg, "", nil
	}
	sealer := keyringSealer{a.Keys}
	if cfg.Credentials.Password, _, err = wsconfig.OpenField(sealer, ws, "/diagnostics/dhcp/password", src.Password); err != nil {
		return dhcp.Config{}, "", err
	}
	if cfg.Credentials.EnablePassword, _, err = wsconfig.OpenField(sealer, ws, "/diagnostics/dhcp/enable_password", src.EnablePassword); err != nil {
		return dhcp.Config{}, "", err
	}
	// The revision identifies the configuration: a new Apply never shows
	// the previous source's cached pools.
	return cfg, strconv.Itoa(rev.Revision), nil
}

// iperfSettings returns ws's iPerf settings.
func (a *App) iperfSettings(ctx context.Context, ws string) (iperf.Settings, error) {
	agg, _, err := a.ConfigSvc.ActiveSealed(ctx, ws)
	if err != nil {
		return iperf.Settings{}, err
	}
	return agg.Diagnostics.IPerf, nil
}

func (a *App) newDiagnostics() {
	a.DHCP = &dhcp.Service{Provider: a.dhcpProvider, Step: a.Config.DHCPStepTimeout.D(), Total: a.Config.DHCPTotalTimeout.D()}
	if a.Config.IPerfPath != "" {
		a.IPerf = &iperf.Runner{Path: a.Config.IPerfPath, Total: a.Config.IPerfTimeout.D(),
			Audit: func(ctx context.Context, actor, ws, action, object, result string, detail map[string]any) {
				if err := a.Auth.Audit(ctx, actor, ws, action, object, result, detail); err != nil {
					a.Logger.Warn("iperf audit failed", "error", err.Error())
				}
			}}
	}
}
