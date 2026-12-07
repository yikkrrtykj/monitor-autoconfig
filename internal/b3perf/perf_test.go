// Package b3perf holds the opt-in B3 integration and performance run
// (B3-10): 50 / 200 / 1000 devices per Workspace, three Workspaces, 64
// players each, the real Ping, players, topology and live runtimes, the
// real HTTP API with mixed concurrent reads, history reads, normal and
// slow SSE clients, while refresh and composition run. Synthetic data in a
// temporary database and an in-memory Prometheus; no external system.
// Isolated numbers, not D1 site evidence.
package b3perf

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/topology"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

var ctx = context.Background()

type dist struct {
	N             int `json:"n"`
	P50, P95, P99 float64
	Max           float64
}

func summarise(d []time.Duration) dist {
	if len(d) == 0 {
		return dist{}
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	q := func(p float64) float64 { return float64(d[int(p*float64(len(d)-1))].Microseconds()) / 1000 }
	return dist{N: len(d), P50: q(0.5), P95: q(0.95), P99: q(0.99), Max: q(1)}
}

var (
	jobRe = regexp.MustCompile(`job="([^"]+)"`)
	setRe = regexp.MustCompile(`(target_ip|instance)=~?"([^"]+)"`)
)

// memProm serves raw ICMP series for every address of a query and range
// results for history templates.
type memProm struct {
	at    time.Time
	calls atomic.Int64
}

func (m *memProm) QueryRawSamples(_ context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	m.calls.Add(1)
	job := jobRe.FindStringSubmatch(q)
	set := setRe.FindStringSubmatch(q)
	if job == nil || set == nil {
		return nil, nil
	}
	var out []prom.RawSeries
	for _, a := range strings.Split(strings.ReplaceAll(set[2], `\\.`, "."), "|") {
		h := 0
		for _, c := range a {
			h = h*31 + int(c)
		}
		lbl := func(name string, extra ...string) map[string]string {
			l := map[string]string{"__name__": name, "job": job[1], set[1]: a, "instance": a}
			for i := 0; i+1 < len(extra); i += 2 {
				l[extra[i]] = extra[i+1]
			}
			return l
		}
		up, ps, rtt := prom.RawSeries{Labels: lbl("up")}, prom.RawSeries{Labels: lbl("probe_success")}, prom.RawSeries{Labels: lbl("probe_icmp_duration_seconds", "phase", "rtt")}
		for i := 0; i < 300; i++ {
			ts := float64(at.Add(-time.Duration(299-i)*2*time.Second).UnixMilli()) / 1000
			ok := float64(1)
			if (h+i)%97 == 0 {
				ok = 0
			}
			up.Samples = append(up.Samples, prom.Sample{T: ts, V: 1})
			ps.Samples = append(ps.Samples, prom.Sample{T: ts, V: ok})
			if ok == 1 {
				rtt.Samples = append(rtt.Samples, prom.Sample{T: ts, V: float64(1+(h+i)%60) / 1000})
			}
		}
		out = append(out, up, ps, rtt)
	}
	return out, nil
}

func (m *memProm) QueryRange(_ context.Context, q string, start, end time.Time, step time.Duration) ([]prom.RawSeries, error) {
	m.calls.Add(1)
	rs := prom.RawSeries{Labels: map[string]string{}}
	for t := start; !t.After(end); t = t.Add(step) {
		v := 10.0
		switch {
		case strings.HasPrefix(q, "sum_over_time(probe_success"):
			v = 9
		case strings.HasPrefix(q, "min_over_time"):
			v = 0.001
		case strings.HasPrefix(q, "max_over_time"):
			v = 0.004
		case strings.HasPrefix(q, "sum_over_time(probe_icmp"):
			v = 0.018
		}
		rs.Samples = append(rs.Samples, prom.Sample{T: float64(t.UnixMilli()) / 1000, V: v})
	}
	return []prom.RawSeries{rs}, nil
}

func addr(ws, i int) string { return fmt.Sprintf("10.%d.%d.%d", 100+ws, i/250, 1+i%250) }

// seed inserts n backbone devices with a chain of links and evidence.
func seed(t *testing.T, s *storage.Store, ws string, wsn, n int, now time.Time) {
	ts := timefmt.Format(now.Add(-time.Hour))
	exp := timefmt.Format(now.Add(time.Hour))
	err := s.Write(ctx, func(tx *sql.Tx) error {
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("dev-%05d", i)
			if _, err := tx.ExecContext(ctx, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at) VALUES (?, ?, 'switch', 'access', 'verified', 'active', ?, ?, ?)`,
				ws, id, fmt.Sprintf("sw-%d-%05d", wsn, i), ts, ts); err != nil {
				return err
			}
			for p := 1; p <= 2; p++ {
				if _, err := tx.ExecContext(ctx, `INSERT INTO ports (workspace_id, device_id, id, name_key, display_name, kind, state, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'physical', 'present', ?, ?)`,
					ws, id, fmt.Sprintf("%s-p%d", id, p), fmt.Sprintf("gi%d", p), fmt.Sprintf("Gi1/0/%d", p), ts, ts); err != nil {
					return err
				}
			}
			if i == 0 {
				continue
			}
			prev := fmt.Sprintf("dev-%05d", i-1)
			lid := fmt.Sprintf("L%05d", i)
			if _, err := tx.ExecContext(ctx, `INSERT INTO links (workspace_id, id, a_device_id, a_port_id, b_device_id, b_port_id, state, first_seen, last_seen, expires_at) VALUES (?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)`,
				ws, lid, prev, prev+"-p1", id, id+"-p2", ts, ts, exp); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO link_evidence (workspace_id, link_id, source, observed_at, expires_at) VALUES (?, ?, 'lldp', ?, ?)`, ws, lid, ts, exp); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type report struct {
	Devices        int             `json:"devices_per_workspace"`
	Workspaces     int             `json:"workspaces"`
	Players        int             `json:"players_per_workspace"`
	PingRefresh    dist            `json:"ping_refresh_ms"`
	PlayersRefresh dist            `json:"players_refresh_ms"`
	TopoRefresh    dist            `json:"topology_refresh_ms"`
	TopoOverlay    dist            `json:"topology_overlay_ms"`
	Compose        dist            `json:"compose_ms"`
	Reads          map[string]dist `json:"reads_ms"`
	History        dist            `json:"history_ms"`
	SSEEvents      int64           `json:"sse_events_received"`
	SSEResyncs     int64           `json:"sse_resyncs"`
	SlowClients    int             `json:"slow_clients"`
	Errors         int64           `json:"errors"`
	Violations     []string        `json:"violations"`
	HeapAllocBytes uint64          `json:"heap_alloc_bytes"`
	Goroutines     int             `json:"goroutines_after"`
	PromCalls      int64           `json:"prometheus_calls"`
	ReadsDuringRun int64           `json:"reads_total"`
}

// Budgets (PERFORMANCE-CONTRACT B3): read P95 <= 100 ms, history P95 <= 1 s.
const (
	readBudgetMs    = 100.0
	historyBudgetMs = 1000.0
)

func TestB3Performance(t *testing.T) {
	out := os.Getenv("MONITOR_V2_B3_PERF_OUT")
	if out == "" {
		t.Skip("set MONITOR_V2_B3_PERF_OUT to run the B3 performance run")
	}
	sizes := []int{50, 200, 1000}
	if v := os.Getenv("MONITOR_V2_B3_PERF_SIZES"); v != "" {
		sizes = nil
		for _, f := range strings.Split(v, ",") {
			n, _ := strconv.Atoi(f)
			sizes = append(sizes, n)
		}
	}
	var reports []report
	total := 0
	for _, n := range sizes {
		r := run(t, n)
		total += len(r.Violations)
		reports = append(reports, r)
	}
	b, _ := json.MarshalIndent(reports, "", "  ")
	if err := os.WriteFile(out, b, 0o600); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("B3 performance violations: %d\n", total)
	if total != 0 {
		t.Fatalf("violations: %s", b)
	}
}

func run(t *testing.T, n int) report {
	const W = 3
	now := time.Now().UTC()
	// The configuration is applied (and the probe authorization windows
	// opened, B3-R3) an hour before the measured run, as in a running event.
	var clockAt atomic.Int64
	clockAt.Store(now.Add(-time.Hour).UnixNano())
	clock := func() time.Time { return time.Unix(0, clockAt.Load()).UTC() }
	store := testutil.Store(t)
	authSvc, err := auth.NewService(store, auth.Options{IdleTimeout: time.Hour, AbsoluteTimeout: 12 * time.Hour,
		KioskMaxTTL: 24 * time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 50, Lockout: time.Minute, PasswordIterations: 1000})
	if err != nil {
		t.Fatal(err)
	}
	mp := &memProm{at: now}
	pl := &players.Runtime{Now: clock, Store: store}
	rt := ping.NewRuntime(ping.Options{Reader: mp, Players: pl, Store: store, Now: clock, ValidFor: time.Hour})
	pl.Ping = rt
	rec := &topology.Recorder{Store: store}
	topo := &topology.Runtime{Store: store, Recorder: rec, Ping: rt, Now: clock}
	var wss []string
	var pcfgs []ping.Config
	plc := map[string]players.Config{}
	tc := map[string]topology.Config{}
	uid, err := authSvc.CreateUser(ctx, "perf", "reader", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	for w := 0; w < W; w++ {
		ws := fmt.Sprintf("ws-%d", w)
		wss = append(wss, ws)
		testutil.Workspace(t, store, ws)
		seed(t, store, ws, w, n, now)
		if err := authSvc.Grant(ctx, "perf", uid, auth.RoleOperator, ws); err != nil {
			t.Fatal(err)
		}
		wf := ping.WorkspaceFile{}
		for i := 0; i < n && i < ping.MaxConfiguredTargets; i++ {
			job := []string{"infra-core-ping", "infra-dist-ping", "infra-srv-ping"}[i%3]
			wf.Targets = append(wf.Targets, ping.TargetFile{Job: job, Address: addr(w, i), Name: fmt.Sprintf("t-%d", i)})
		}
		var static []string
		for team := 1; team <= 16; team++ {
			for seat := 1; seat <= 4; seat++ {
				static = append(static, fmt.Sprintf("%d-%d=10.%d.%d.%d", team, seat, 200+w, team, seat))
			}
		}
		raw, _ := json.Marshal(map[string]any{"enabled": true, "layout": "tournament-64-233", "static": static})
		wf.Players = raw
		cfg, err := ping.Validate(ws, wf)
		if err != nil {
			t.Fatal(err)
		}
		pcfgs = append(pcfgs, cfg)
		if plc[ws], err = players.Parse(raw); err != nil {
			t.Fatal(err)
		}
		tc[ws] = topology.Config{Enabled: true, RefreshSeconds: 5}
	}
	pl.Apply(plc)
	rt.Apply(pcfgs)
	if err := ping.SyncTargetWindows(ctx, store, pcfgs, clock()); err != nil {
		t.Fatal(err)
	}
	clockAt.Store(now.UnixNano())
	topo.Apply(tc)
	hub := snapshot.NewHub(snapshot.NewBuilder(store, 2*time.Minute, nil), store, 30*time.Second, nil)
	srcs := map[string]live.Source{
		live.DomainPing: func(ws string) (live.State, bool) {
			v, ok := rt.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: v.Version, ConfigGeneration: v.ConfigGeneration, ComputedAt: v.ComputedAt, ValidUntil: v.ValidUntilTime(), Full: v.Body(true), Redacted: v.Body(false)}, true
		},
		live.DomainPlayers: func(ws string) (live.State, bool) {
			p, ok := pl.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: p.Version, ConfigGeneration: p.ConfigGeneration, ValidUntil: p.ValidUntilTime(), Full: p.Body(true), Redacted: p.Body(false)}, true
		},
		live.DomainTournament: func(ws string) (live.State, bool) {
			p, ok := pl.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: p.Version, ConfigGeneration: p.ConfigGeneration, ValidUntil: p.ValidUntilTime(), Full: p.KioskBody(), Redacted: p.KioskBody()}, true
		},
		live.DomainTopology: func(ws string) (live.State, bool) {
			p, ok := topo.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: p.Version, ConfigGeneration: p.ConfigGeneration, ValidUntil: p.ValidUntilTime(), Full: p.Body(true), Redacted: p.Body(false)}, true
		},
	}
	comp := live.NewComposer(srcs, clock)
	comp.SetWorkspaces(wss)
	api := httpapi.New(httpapi.Deps{Store: store, Auth: authSvc, Workspaces: workspace.New(store), Inventory: inventory.New(store), Snapshots: hub,
		Ping: rt, History: ping.NewHistorian(mp, nil), Players: pl, Topology: topo, TopologyLog: rec, Live: comp, Now: clock,
		SSE:    httpapi.SSEOptions{MaxConnections: 256, MaxPerPrincipal: 64, Revalidate: time.Second, QueueSize: 16},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Ready: func(context.Context) map[string]string { return map[string]string{"storage": "ok"} }})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	resp, err := client.Post(srv.URL+"/api/v2/auth/login", "application/json", strings.NewReader(`{"username":"reader","password":"correct horse battery"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()

	rep := report{Devices: n, Workspaces: W, Players: 64, Reads: map[string]dist{}}
	var pingD, plD, topoD, compD, overlayD []time.Duration
	// D-F03: between structural refreshes, node health follows each Ping
	// version as an overlay only.
	overlayTick := func() {
		for _, ws := range wss {
			s := time.Now()
			rt.Refresh(ctx, ws)
			pingD = append(pingD, time.Since(s))
			s = time.Now()
			if !topo.OverlayOne(ws) {
				t.Errorf("no overlay for %s after a new Ping version", ws)
			}
			overlayD = append(overlayD, time.Since(s))
		}
		s := time.Now()
		comp.Compose()
		compD = append(compD, time.Since(s))
	}
	refreshAll := func() {
		for _, ws := range wss {
			s := time.Now()
			rt.Refresh(ctx, ws)
			pingD = append(pingD, time.Since(s))
		}
		s := time.Now()
		pl.Refresh(ctx)
		plD = append(plD, time.Since(s))
		for _, ws := range wss {
			s := time.Now()
			if err := topo.RefreshOne(ctx, ws); err != nil {
				t.Fatal(err)
			}
			topoD = append(topoD, time.Since(s))
		}
		s = time.Now()
		comp.Compose()
		compD = append(compD, time.Since(s))
	}
	refreshAll()
	// The measured workload computes windowed results: no target may be
	// left without its probe authorization window (B3-R3).
	for _, ws := range wss {
		v, ok := rt.Get(ws)
		if !ok {
			t.Fatalf("no ping view for %s", ws)
		}
		for _, r := range v.Targets {
			if strings.HasPrefix(r.Scope, "authorization_") {
				t.Fatalf("target %s not authorized in the perf setup: %s", r.Key, r.Scope)
			}
		}
	}

	// SSE: two reading and two slow (never reading) clients per Workspace.
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	var sseEvents atomic.Int64
	var sseWG sync.WaitGroup
	for _, ws := range wss {
		for k := 0; k < 4; k++ {
			req, _ := http.NewRequestWithContext(sseCtx, "GET", srv.URL+"/api/v2/workspaces/"+ws+"/stream", nil)
			sc := &http.Client{Jar: jar}
			r, err := sc.Do(req)
			if err != nil || r.StatusCode != 200 {
				t.Fatalf("stream: %v", err)
			}
			if k >= 2 {
				rep.SlowClients++
				defer r.Body.Close() // never read: the server must not block on it
				continue
			}
			sseWG.Add(1)
			go func() {
				defer sseWG.Done()
				defer r.Body.Close()
				br := bufio.NewReader(r.Body)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(line, "event: ") {
						sseEvents.Add(1)
					}
				}
			}()
		}
	}

	// Mixed load: refresh + compose every 200 ms (changes every tick) while
	// readers run.
	stop := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(1)
	tick := 0
	go func() {
		defer bg.Done()
		tk := time.NewTicker(200 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				now = now.Add(time.Second)
				mp.at = now
				if tick++; tick%2 == 0 {
					refreshAll()
				} else {
					overlayTick()
				}
			}
		}
	}()
	type sample struct {
		class string
		d     time.Duration
	}
	var mu sync.Mutex
	samples := map[string][]time.Duration{}
	var errs, reads atomic.Int64
	pv, _ := rt.Get(wss[0])
	keys := []string{}
	for _, tg := range pv.Targets {
		keys = append(keys, tg.Key)
		if len(keys) == 4 {
			break
		}
	}
	var wg sync.WaitGroup
	readers, perReader := 16, 150
	for g := 0; g < readers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for i := 0; i < perReader; i++ {
				ws := wss[rng.Intn(W)]
				base := srv.URL + "/api/v2/workspaces/" + ws
				var class, url string
				switch rng.Intn(8) {
				case 0:
					class, url = "ping", base+"/ping"
				case 1:
					class, url = "players", base+"/players"
				case 2:
					class, url = "tournament", base+"/projections/tournament"
				case 3:
					class, url = "topology", base+"/topology"
				case 4:
					class, url = "inspector", base+fmt.Sprintf("/topology/nodes/dev-%05d", rng.Intn(n))
				case 5:
					class, url = "live", base+"/live"
				case 6:
					class, url = "ping_target", base+"/ping/targets/"+strings.ReplaceAll(keys[rng.Intn(len(keys))], "|", "%7C")
					if ws != wss[0] {
						class, url = "ping", base+"/ping"
					}
				default:
					class, url = "history", srv.URL+"/api/v2/workspaces/"+wss[0]+"/ping/history?range=24h&target="+strings.ReplaceAll(keys[rng.Intn(len(keys))], "|", "%7C")
				}
				s := time.Now()
				r, err := client.Get(url)
				if err != nil {
					errs.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, r.Body)
				r.Body.Close()
				d := time.Since(s)
				reads.Add(1)
				if r.StatusCode != 200 && !(class == "history" && r.StatusCode == 429) {
					errs.Add(1)
				}
				mu.Lock()
				samples[class] = append(samples[class], d)
				mu.Unlock()
			}
		}(g)
	}
	wg.Wait()
	close(stop)
	bg.Wait()
	sseCancel()
	sseWG.Wait()
	for class, d := range samples {
		ds := summarise(d)
		if class == "history" {
			rep.History = ds
			if ds.P95 > historyBudgetMs {
				rep.Violations = append(rep.Violations, fmt.Sprintf("history p95 %.1f ms", ds.P95))
			}
			continue
		}
		rep.Reads[class] = ds
		if ds.P95 > readBudgetMs {
			rep.Violations = append(rep.Violations, fmt.Sprintf("%s p95 %.1f ms", class, ds.P95))
		}
	}
	rep.PingRefresh, rep.PlayersRefresh, rep.TopoRefresh, rep.Compose = summarise(pingD), summarise(plD), summarise(topoD), summarise(compD)
	rep.TopoOverlay = summarise(overlayD)
	if rep.TopoOverlay.N == 0 {
		rep.Violations = append(rep.Violations, "no topology overlay measured")
	}
	// Composition must not be held by slow SSE clients.
	if rep.Compose.Max > readBudgetMs {
		rep.Violations = append(rep.Violations, fmt.Sprintf("compose max %.1f ms (blocked by subscribers?)", rep.Compose.Max))
	}
	rep.Errors, rep.ReadsDuringRun, rep.SSEEvents = errs.Load(), reads.Load(), sseEvents.Load()
	rep.SSEResyncs = api.SSEStats().Resyncs
	if rep.Errors > 0 {
		rep.Violations = append(rep.Violations, fmt.Sprintf("%d errors", rep.Errors))
	}
	if rep.SSEEvents == 0 {
		rep.Violations = append(rep.Violations, "no SSE events delivered")
	}
	// Correctness under load: every player seat present, no AP node.
	p, _ := pl.Get(wss[1])
	if len(p.Teams) != 16 || p.Counts[players.StatusNotConfigured] != 0 {
		rep.Violations = append(rep.Violations, "players view incomplete")
	}
	if tp, _ := topo.Get(wss[2]); len(tp.Nodes) != n || len(tp.Edges) != n-1 {
		rep.Violations = append(rep.Violations, fmt.Sprintf("topology %d nodes %d edges", len(tp.Nodes), len(tp.Edges)))
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	rep.HeapAllocBytes, rep.Goroutines, rep.PromCalls = ms.HeapAlloc, runtime.NumGoroutine(), mp.calls.Load()
	if rep.Violations == nil {
		rep.Violations = []string{}
	}
	return rep
}
