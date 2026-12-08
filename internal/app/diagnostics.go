package app

import (
	"context"
	"fmt"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/dhcp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-D F01/R08: operator diagnostics read the active configuration at
// request time (no runtime reload); secrets are opened server-side only.

// dhcpProvider returns ws's DHCP source with its secrets opened only when ws
// is active, binding the fingerprint to both lifecycle generation and config revision.
func (a *App) dhcpProvider(ctx context.Context, ws string) (dhcp.Config, string, error) {
	wsRow, err := a.Workspaces.Get(ctx, ws)
	if err != nil {
		return dhcp.Config{}, "", err
	}
	if wsRow.Lifecycle != workspace.StateActive {
		return dhcp.Config{}, "", &dhcp.Error{Code: dhcp.ErrWorkspaceInactive, Detail: wsRow.Lifecycle}
	}
	agg, rev, err := a.ConfigSvc.ActiveSealed(ctx, ws)
	if err != nil {
		return dhcp.Config{}, "", err
	}
	src := agg.Diagnostics.DHCP
	cfg := dhcp.Config{
		Kind:                src.Kind,
		Address:             src.Address,
		Port:                src.Port,
		URL:                 src.URL,
		Credentials:         dhcp.Credentials{Username: src.Username},
		SSHHostKey:          src.SSHHostKey,
		SSHLegacyAlgorithms: src.SSHLegacyAlgorithms,
		RefreshSeconds:      src.RefreshSeconds,
	}
	fp := fmt.Sprintf("g%d:r%d", wsRow.Generation, rev.Revision)
	if cfg.Kind == "" {
		return cfg, fp, nil
	}
	sealer := keyringSealer{a.Keys}
	if cfg.Credentials.Password, _, err = wsconfig.OpenField(sealer, ws, "/diagnostics/dhcp/password", src.Password); err != nil {
		return dhcp.Config{}, "", err
	}
	if cfg.Credentials.EnablePassword, _, err = wsconfig.OpenField(sealer, ws, "/diagnostics/dhcp/enable_password", src.EnablePassword); err != nil {
		return dhcp.Config{}, "", err
	}
	// Lifecycle generation + revision identify the active scope: Apply or
	// lifecycle changes never serve cached data from a previous source/epoch.
	return cfg, fp, nil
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
