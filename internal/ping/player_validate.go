package ping

import (
	"context"
	"errors"
	"sort"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
)

// Reasons a player target is not published (B3-R2-1).
const (
	PlayerOccupiedConfigured = "occupied_by_configured_target"
	PlayerOccupiedCustom     = "occupied_by_custom_target"
	PlayerOccupiedOtherWS    = "held_by_other_workspace"
	PlayerOccupiedDevice     = "occupied_by_device"
	PlayerHolderUnverified   = "holder_unverified"
)

var errPlayerWorkspaceInactive = errors.New("workspace_inactive")

// ValidatePlayerTargets checks, before the players runtime offers or writes
// them, that no player target address is occupied by another domain of the
// same Workspace (configured or custom targets, B0 device holders) or by
// another Workspace (configured targets, dynamic claims, B0 holders, player
// targets). It returns the free targets and the dropped addresses with
// their reason; an error means nothing was verified and nothing new may be
// published.
func (r *Runtime) ValidatePlayerTargets(ctx context.Context, ws string, ts []Target) ([]Target, map[string]string, error) {
	if r.o.ActiveWorkspace != nil {
		active, err := r.o.ActiveWorkspace(ctx, ws)
		if err != nil {
			return nil, nil, err
		}
		if !active {
			return nil, nil, errPlayerWorkspaceInactive
		}
	}
	r.mu.Lock()
	st := r.ws[ws]
	var others []string
	for id := range r.ws {
		if id != ws {
			others = append(others, id)
		}
	}
	r.mu.Unlock()
	sort.Strings(others)

	occupied := map[string]string{}
	if st != nil {
		st.mu.Lock()
		cfg := st.cfg
		st.mu.Unlock()
		for _, t := range cfg.Targets {
			occupied[t.Address] = PlayerOccupiedConfigured
		}
		if cfg.Custom.Enabled && r.o.Custom != nil {
			customs, states, _, err := r.o.Custom.Load(ctx, ws)
			if err != nil {
				return nil, nil, err
			}
			for _, c := range customs {
				if c.Kind == KindIPv4 {
					occupied[c.Address] = PlayerOccupiedCustom
				}
			}
			for _, s := range states {
				if s.IP != "" {
					occupied[s.IP] = PlayerOccupiedCustom
				}
			}
		}
	}
	otherPlayers := map[string]bool{}
	if r.o.Players != nil {
		for _, o := range others {
			for _, t := range r.o.Players.PingTargets(o) {
				otherPlayers[t.Address] = true
			}
		}
	}
	extra := r.extraClaimsCopy()

	var b infra.Bindings
	hasAttr := r.o.Attributor != nil
	if hasAttr {
		addrs := make([]string, 0, len(ts))
		for _, t := range ts {
			addrs = append(addrs, t.Address)
		}
		now := r.o.Now().UTC()
		var err error
		if b, err = r.o.Attributor.Resolve(ctx, ws, nil, addrs, now.Add(-infra.APWindow), now); err != nil {
			return nil, nil, err
		}
		if !b.Active {
			return nil, nil, errPlayerWorkspaceInactive
		}
	}

	out := make([]Target, 0, len(ts))
	dropped := map[string]string{}
	r.mu.Lock()
	for _, t := range ts {
		why := occupied[t.Address]
		switch {
		case why != "":
		case claimedByOther(ws, t.Address, r.claims, extra) || otherPlayers[t.Address]:
			why = PlayerOccupiedOtherWS
		case hasAttr:
			if holders, queried := b.HoldersOf(t.Address); !queried {
				why = PlayerHolderUnverified
			} else if postOtherHeld(ws, holders) {
				why = PlayerOccupiedOtherWS
			} else if len(holders) > 0 {
				why = PlayerOccupiedDevice
			}
		}
		if why != "" {
			dropped[t.Address] = why
			continue
		}
		out = append(out, t)
	}
	r.mu.Unlock()
	return out, dropped, nil
}
