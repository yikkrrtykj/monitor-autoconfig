package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-C C4: the runtimes take each Workspace's configuration from two
// sources. A Workspace whose active revision manages a section (schema 2,
// non-null section) runs that section from the database; the runtime files
// stay authoritative for every other Workspace and section. A managed
// section that the runtime rejects keeps that Workspace's previously applied
// entry (never a partial plan), and the module reports the failure for the
// revision so the apply operation can recover it.

// keyringSealer seals configuration secrets with a key derived from the
// instance keyring per Workspace (salt) and purpose.
type keyringSealer struct{ k *backupkey.Keyring }

func (s keyringSealer) KeyID() string { return s.k.ActiveID() }
func (s keyringSealer) Key(kid, ws string) ([]byte, error) {
	return s.k.DeriveKey(kid, []byte(ws), "monitor-v2 config secret")
}

// lastApplied keeps, per module, the entries each Workspace last ran with
// (the fallback when a managed section is rejected at load time).
type lastApplied struct {
	collection map[string]collect.Workspace
	infra      map[string]infra.Config
	monitor    map[string]ping.Config
	// File plans that parsed last (a file that stops parsing keeps them).
	collectionFile *collect.Plan
	infraFile      *infra.Plan
	monitorFile    []ping.Config
}

func strict(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

func (a *App) managedConfigs(ctx context.Context) map[string]wsconfig.Managed {
	m, err := wsconfig.ManagedConfigs(ctx, a.Store.Reader())
	if err != nil {
		a.Logger.Warn("managed configuration unreadable; using the runtime files only", "error", err.Error())
		return nil
	}
	return m
}

// composeCollection merges the collection file plan with managed sections.
func (a *App) composeCollection(file collect.Plan, managed map[string]wsconfig.Managed) (collect.Plan, map[string]int, map[string]string) {
	revs, errs := map[string]int{}, map[string]string{}
	byID := map[string]collect.Workspace{}
	order := []string{}
	for _, w := range file.Workspaces {
		byID[w.ID] = w
		order = append(order, w.ID)
	}
	for ws, m := range managed {
		revs[ws] = m.Revision
		if m.Collection == nil {
			continue
		}
		var wf collect.WorkspaceFile
		var w collect.Workspace
		err := strict(m.Collection, &wf)
		if err == nil {
			wf.ID = ws
			w, err = collect.ValidateWorkspace(wf, collect.OSEnv())
		}
		if err != nil {
			errs[ws] = "collection_rejected"
			if prev, ok := a.last.collection[ws]; ok {
				w = prev
			} else {
				delete(byID, ws)
				continue
			}
		}
		if _, ok := byID[ws]; !ok {
			order = append(order, ws)
		}
		byID[ws] = w
	}
	var out collect.Plan
	for _, id := range order {
		if w, ok := byID[id]; ok {
			out.Workspaces = append(out.Workspaces, w)
		}
	}
	return out, revs, errs
}

func (a *App) composeInfra(file infra.Plan, managed map[string]wsconfig.Managed) (infra.Plan, map[string]int, map[string]string) {
	revs, errs := map[string]int{}, map[string]string{}
	byID := map[string]infra.Config{}
	for _, c := range file.Workspaces {
		byID[c.WorkspaceID] = c
	}
	for ws, m := range managed {
		revs[ws] = m.Revision
		if m.Infra == nil {
			continue
		}
		var wf infra.WorkspaceFile
		var c infra.Config
		err := strict(m.Infra, &wf)
		if err == nil && wf.Wireless != nil && wf.Wireless.PublishTargets {
			// The B2 wireless gate: AP target publication stays off.
			err = errors.New("ap publication gate closed")
		}
		if err == nil {
			wf.ID = ws
			c, err = infra.Validate(wf)
		}
		if err != nil {
			errs[ws] = "infra_rejected"
			prev, ok := a.last.infra[ws]
			if !ok {
				delete(byID, ws)
				continue
			}
			c = prev
		}
		byID[ws] = c
	}
	var out infra.Plan
	for _, c := range byID {
		out.Workspaces = append(out.Workspaces, c)
	}
	sortInfra(out.Workspaces)
	return out, revs, errs
}

func (a *App) composeMonitor(file []ping.Config, managed map[string]wsconfig.Managed) ([]ping.Config, map[string]int, map[string]string) {
	revs, errs := map[string]int{}, map[string]string{}
	byID := map[string]ping.Config{}
	for _, c := range file {
		byID[c.WorkspaceID] = c
	}
	for ws, m := range managed {
		revs[ws] = m.Revision
		if m.Monitor == nil {
			continue
		}
		var wf ping.WorkspaceFile
		var c ping.Config
		err := strict(m.Monitor, &wf)
		if err == nil {
			c, err = ping.Validate(ws, wf)
		}
		if err != nil {
			errs[ws] = "monitor_rejected"
			prev, ok := a.last.monitor[ws]
			if !ok {
				delete(byID, ws)
				continue
			}
			c = prev
		}
		byID[ws] = c
	}
	out := make([]ping.Config, 0, len(byID))
	for _, c := range byID {
		out = append(out, c)
	}
	sortPing(out)
	return out, revs, errs
}

// track records the loaded revisions of a module; Workspaces whose managed
// section was rejected carry the reason.
func (a *App) track(module string, revs map[string]int, configured map[string]bool, errs map[string]string, at time.Time) {
	ok := map[string]int{}
	for ws, rev := range revs {
		if errs[ws] == "" {
			ok[ws] = rev
		}
	}
	a.Loaded.Set(module, ok, configured, at)
	for ws, reason := range errs {
		a.Loaded.SetError(module, ws, revs[ws], at, reason)
	}
}

// configDriver loads and verifies one runtime module for the executor.
type configDriver struct {
	a      *App
	module string
	apply  func(context.Context)
	verify func(ws string, loaded wsconfig.Loaded) (published, sampled string)
}

var errNotLoaded = errors.New("runtime did not load the revision")

func (d configDriver) Load(ctx context.Context, ws string, rev int, _ bool) error {
	d.apply(ctx)
	l, ok := d.a.Loaded.Get(d.module, ws)
	switch {
	case !ok || l.Revision != rev:
		return errNotLoaded
	case l.Error != "":
		return errors.New(l.Error)
	}
	return nil
}

func (d configDriver) Verify(_ context.Context, ws string, rev int, _ time.Time) wsconfig.Verification {
	l, ok := d.a.Loaded.Get(d.module, ws)
	if !ok || l.Revision != rev {
		return wsconfig.Verification{Loaded: wsconfig.StepPending, Published: wsconfig.StepPending, Sampled: wsconfig.StepPending}
	}
	if l.Error != "" {
		return wsconfig.Verification{Loaded: wsconfig.StepFailed, Error: l.Error}
	}
	if !l.Configured {
		// The revision turns the module off for this Workspace.
		return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepNotApplicable, Sampled: wsconfig.StepNotApplicable}
	}
	p, s := d.verify(ws, l)
	return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: p, Sampled: s}
}

// computedSince reports whether a published computed_at is not older than
// the load.
func computedSince(computedAt string, l wsconfig.Loaded) bool {
	t, err := timefmt.Parse(computedAt)
	return err == nil && !t.Before(l.At.Truncate(time.Millisecond))
}

func step(ok bool) string {
	if ok {
		return wsconfig.StepDone
	}
	return wsconfig.StepPending
}

// configDrivers are the executor's drivers of the enabled runtimes; the
// projection (basics, big screen, Remote OB / Business VLAN display) is
// read from the active revision at each read and has no runtime to load.
func (a *App) configDrivers() map[string]wsconfig.Driver {
	out := map[string]wsconfig.Driver{}
	if a.Collection != nil {
		out["collection"] = configDriver{a: a, module: "collection", apply: a.applyCollectionFile,
			verify: func(ws string, _ wsconfig.Loaded) (string, string) {
				st := a.Collection.Status()
				in := false
				for _, w := range st.Workspaces {
					in = in || w == ws
				}
				// Collection samples follow each target's own period; the
				// scheduled plan is the published state.
				return step(in && st.Plan.State == "applied"), wsconfig.StepNotApplicable
			}}
	}
	if a.Infra != nil {
		out["infra"] = configDriver{a: a, module: "infra", apply: a.applyInfraFile,
			verify: func(ws string, _ wsconfig.Loaded) (string, string) {
				full, _, ok := a.Infra.GetPair(ws)
				return step(ok), step(ok && full.Freshness == "fresh")
			}}
	}
	if a.Ping != nil {
		out["ping"] = configDriver{a: a, module: "ping", apply: a.applyMonitorFile,
			verify: func(ws string, l wsconfig.Loaded) (string, string) {
				v, ok := a.Ping.Get(ws)
				pub := ok && computedSince(v.ComputedAt, l)
				return step(pub), step(pub && len(v.SourceErrors) == 0)
			}}
		out["players"] = configDriver{a: a, module: "players", apply: a.applyMonitorFile,
			verify: func(ws string, l wsconfig.Loaded) (string, string) {
				p, ok := a.Players.Get(ws)
				return step(ok && computedSince(p.ComputedAt, l)), wsconfig.StepNotApplicable
			}}
		out["topology"] = configDriver{a: a, module: "topology", apply: a.applyMonitorFile,
			verify: func(ws string, l wsconfig.Loaded) (string, string) {
				p, ok := a.Topology.Get(ws)
				return step(ok && computedSince(p.ComputedAt, l)), wsconfig.StepNotApplicable
			}}
	}
	return out
}

// newConfig builds the configuration service and executor (C2-C4) and
// registers the lifecycle hook that cancels in-flight operations in the
// lifecycle transaction.
func (a *App) newConfig() {
	a.Exec = &wsconfig.Executor{Store: a.Store, Audit: a.Auth.SystemAudit}
	a.ConfigSvc = &wsconfig.Service{Store: a.Store, Sealer: keyringSealer{a.Keys}, Env: collect.OSEnv(), Kick: a.Exec.Kick}
	a.Workspaces.OnLifecycleTx(func(ctx context.Context, tx *sql.Tx, ws, _, _ string, _ int64, now time.Time) error {
		return wsconfig.CancelInFlightTx(ctx, tx, ws, now)
	})
}

func sortInfra(c []infra.Config) {
	sort.Slice(c, func(i, j int) bool { return c[i].WorkspaceID < c[j].WorkspaceID })
}

func sortPing(c []ping.Config) {
	sort.Slice(c, func(i, j int) bool { return c[i].WorkspaceID < c[j].WorkspaceID })
}

// syncTargetWindows persists the Ping target authorization windows (a
// field so tests can inject a storage failure).
func (a *App) syncTargetWindows(ctx context.Context, keep []ping.Config, now time.Time) error {
	if a.windowSync != nil {
		return a.windowSync(ctx, keep, now)
	}
	return ping.SyncTargetWindows(ctx, a.Store, keep, now)
}
