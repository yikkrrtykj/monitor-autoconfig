package infra

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// timedAttributor measures the B0 attribution reads (B2-R01 cost).
type timedAttributor struct {
	a     Attributor
	calls atomic.Int64
	nanos atomic.Int64
}

func (t *timedAttributor) Resolve(ctx context.Context, ws string, subjects []Subject, addresses []string, from, to time.Time) (Bindings, error) {
	st := time.Now()
	b, err := t.a.Resolve(ctx, ws, subjects, addresses, from, to)
	t.nanos.Add(int64(time.Since(st)))
	t.calls.Add(1)
	return b, err
}

// perfSeedB0 writes the B0 identity of one perf Workspace in one
// transaction: the firewall VIP (WAN ifIndex 1..4, tunnels by name), both
// HA units, the SVI switch (Vl names) and every resource device.
func perfSeedB0(t *testing.T, store *storage.Store, ws, prefix string, devices int) {
	at := timefmtEpoch()
	err := store.Write(context.Background(), func(tx *sql.Tx) error {
		dev := func(id, addr string) error {
			if _, err := tx.Exec(`INSERT INTO devices (workspace_id,id,kind,role,identity_state,lifecycle,display_name,created_at,updated_at)
				VALUES (?,?,'switch','core','verified','active',?,?,?)`, ws, id, id, at, at); err != nil {
				return err
			}
			_, err := tx.Exec(`INSERT INTO management_addresses (workspace_id,device_id,address,source,valid_from) VALUES (?,?,?,'perf',?)`, ws, id, addr, at)
			return err
		}
		port := func(devID string, idx int, name string) error {
			p := fmt.Sprintf("%s-p%d", devID, idx)
			if _, err := tx.Exec(`INSERT INTO ports (workspace_id,device_id,id,name_key,display_name,kind,state,created_at,updated_at)
				VALUES (?,?,?,?,?,'physical','present',?,?)`, ws, devID, p, p, p, at, at); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO port_index_map (workspace_id,device_id,port_id,if_index,boot_epoch,valid_from) VALUES (?,?,?,?,'b1',?)`, ws, devID, p, idx, at); err != nil {
				return err
			}
			if name == "" {
				return nil
			}
			_, err := tx.Exec(`INSERT INTO port_names (workspace_id,port_id,name,valid_from) VALUES (?,?,?,?)`, ws, p, name, at)
			return err
		}
		steps := []func() error{
			func() error { return dev("fw", prefix+".1") }, func() error { return dev("u2", prefix+".2") },
			func() error { return dev("u3", prefix+".3") }, func() error { return dev("sw", prefix+".4") },
		}
		for i := 1; i <= 4; i++ {
			i := i
			steps = append(steps, func() error { return port("fw", i, "") })
		}
		for i := 0; i < 4; i++ {
			i := i
			steps = append(steps, func() error { return port("fw", 100+i, "tunnel"+strconv.Itoa(i)) })
		}
		for i := 0; i < 8; i++ {
			v := 10 + i
			steps = append(steps, func() error { return port("sw", 1000+v, "Vl"+strconv.Itoa(v)) })
		}
		for d := 0; d < devices; d++ {
			d := d
			steps = append(steps, func() error { return dev(fmt.Sprintf("d%d", d), fmt.Sprintf("%s.%d", prefix, 5+d)) })
		}
		for _, f := range steps {
			if err := f(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func timefmtEpoch() string { return stamp(epoch0) }

// B2-9 performance (synthetic, isolated; not D1 evidence). Devices are
// spread over Workspaces of at most 250 (MaxGateways / MaxResources): each
// device is one key ICMP target and one Cisco resource target; every tenth
// device is an interconnect with 48 IF-MIB ports (errors/discards); each
// Workspace has 4 WAN lines, an HA pair, 4 tunnels and 8 SVIs. The reader
// serves in-memory series of the size a real Prometheus would return
// (ICMP every 2 s, resources 120 s, uptime 600 s, IF-MIB 30 s, firewall
// 10 s) and counts requests. Run with MONITOR_V2_B2_PERF=1.
func TestB2Performance(t *testing.T) {
	if os.Getenv("MONITOR_V2_B2_PERF") == "" {
		t.Skip("MONITOR_V2_B2_PERF not set")
	}
	var report []map[string]any
	for _, n := range []int{50, 200, 1000} {
		report = append(report, perfRun(t, n))
	}
	b, _ := json.MarshalIndent(report, "", "  ")
	t.Logf("B2 performance report:\n%s", b)
	if p := os.Getenv("MONITOR_V2_B2_PERF_OUT"); p != "" {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

type perfReader struct {
	fakeReader
	delay map[string]time.Duration
}

func (p *perfReader) QueryRawSamples(ctx context.Context, promql string, at time.Time) ([]prom.RawSeries, error) {
	if d := p.delay[jobOf(promql)]; d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			p.calls.Add(1)
			return nil, ctx.Err()
		}
	}
	return p.fakeReader.QueryRawSamples(ctx, promql, at)
}

func perfWorkspace(ws, prefix string, devices int) (Config, []Series) {
	cfg := Config{WorkspaceID: ws, FirewallScrapeInterval: 10 * time.Second, SwitchIfmibInterval: 30 * time.Second,
		ISP: ISPConfig{DiscoveryMaxAge: 30 * time.Minute}}
	vip := prefix + ".1"
	cfg.Firewall = &Firewall{Name: "fw", VIP: vip, HAMode: "active_standby", Units: []UnitFile{{Name: "a", Address: prefix + ".2"}, {Name: "b", Address: prefix + ".3"}}}
	from := end.Add(-17 * time.Minute)
	var s []Series
	for i := 1; i <= 4; i++ {
		cfg.ISP.Lines = append(cfg.ISP.Lines, ISPLineFile{Name: "isp" + strconv.Itoa(i), MetricTarget: vip, MetricIfIndex: i})
		s = append(s, counterSeries("ifHCInOctets", vip, i, mbpsCounter(float64(10*i), from, end)), counterSeries("ifHCOutOctets", vip, i, mbpsCounter(float64(i), from, end)))
	}
	s = append(s, haSeries(prefix+".2", 4, end), haSeries(prefix+".3", 3, end), upSeries(DomainRemoteOB, vip, from, end))
	for i := 0; i < 4; i++ {
		name := "tunnel" + strconv.Itoa(i)
		cfg.Tunnels = append(cfg.Tunnels, Tunnel{ID: "ob-" + strconv.Itoa(i), TunnelFile: TunnelFile{Name: name, Target: vip, Interface: name}})
		s = append(s, port(DomainRemoteOB, vip, name, strconv.Itoa(100+i), 8, from, end)...)
	}
	sw := prefix + ".4"
	s = append(s, bcSeries(DomainBusinessVLAN, "up", sw, nil, gen(from, end, 30*time.Second, func(time.Time) (float64, bool) { return 1, true })))
	for i := 0; i < 8; i++ {
		v := 10 + i
		cfg.VLANs = append(cfg.VLANs, VLAN{ID: "vlan-" + strconv.Itoa(v), Interface: "Vlan" + strconv.Itoa(v), VLANFile: VLANFile{Name: "v", Purpose: "player", Target: sw, VLAN: v}})
		lb := map[string]string{"ifName": "Vl" + strconv.Itoa(v), "ifIndex": strconv.Itoa(1000 + v)}
		step := gen(from, end, 30*time.Second, func(at time.Time) (float64, bool) { return 1e9 + at.Sub(t0).Seconds()*1e6, true })
		for _, m := range []string{"ifHCInOctets", "ifHCOutOctets"} {
			s = append(s, bcSeries(DomainBusinessVLAN, m, sw, lb, step))
		}
		s = append(s, bcSeries(DomainBusinessVLAN, "ifOperStatus", sw, lb, gen(from, end, 30*time.Second, func(time.Time) (float64, bool) { return 1, true })),
			bcSeries(DomainBusinessVLAN, "ifCounterDiscontinuityTime", sw, lb, gen(from, end, 30*time.Second, func(time.Time) (float64, bool) { return 0, true })))
	}
	for d := 0; d < devices; d++ {
		addr := fmt.Sprintf("%s.%d", prefix, 5+d)
		cfg.Gateways = append(cfg.Gateways, Gateway{ID: "icmp:" + addr, Job: "infra-dist-ping", Key: true, GatewayFile: GatewayFile{Name: "sw", Kind: "distribution", Address: addr}})
		cfg.Resources = append(cfg.Resources, Resource{ID: "res:" + addr, ResourceFile: ResourceFile{Name: "sw", Address: addr, Vendor: "cisco"}})
		s = append(s, icmp("infra-dist-ping", addr, end.Add(-70*time.Second), end, 2*time.Second, always(1), nil, 2)...)
		c := func(v float64) func(time.Time) float64 { return func(time.Time) float64 { return v } }
		s = append(s,
			res("cpmCPUTotal5minRev", ResourceJob, addr, map[string]string{"cpmCPUTotalIndex": "1"}, every(2*time.Minute, end.Add(-6*time.Minute), end, c(20))),
			res("ciscoMemoryPoolUsed", ResourceJob, addr, map[string]string{"ciscoMemoryPoolType": "1"}, every(2*time.Minute, end.Add(-6*time.Minute), end, c(30))),
			res("ciscoMemoryPoolFree", ResourceJob, addr, map[string]string{"ciscoMemoryPoolType": "1"}, every(2*time.Minute, end.Add(-6*time.Minute), end, c(70))),
			res("sysUpTime", UptimeJob, addr, nil, every(10*time.Minute, end.Add(-30*time.Minute), end, c(1e6))))
		if d%10 == 0 {
			for p := 1; p <= 48; p++ {
				for _, m := range errorMetrics {
					s = append(s, res(m, ErrorsJob, addr, map[string]string{"ifIndex": strconv.Itoa(p)}, every(30*time.Second, end.Add(-6*time.Minute), end, c(5))))
				}
			}
		}
	}
	return cfg, s
}

func percentile(d []time.Duration, p float64) float64 {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return float64(d[int(float64(len(d)-1)*p)].Microseconds()) / 1000
}

func cpuMillis() float64 {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return float64(ru.Utime.Sec*1000+ru.Stime.Sec*1000) + float64(ru.Utime.Usec+ru.Stime.Usec)/1000
}

func perfRun(t *testing.T, devices int) map[string]any {
	store := testutil.Store(t)
	rd := &perfReader{}
	var plan Plan
	var wss []string
	for w := 0; w*250 < devices; w++ {
		ws := "ws-" + strconv.Itoa(w)
		testutil.Workspace(t, store, ws)
		k := devices - w*250
		if k > 250 {
			k = 250
		}
		cfg, s := perfWorkspace(ws, "10."+strconv.Itoa(w)+".0", k)
		perfSeedB0(t, store, ws, "10."+strconv.Itoa(w)+".0", k)
		plan.Workspaces = append(plan.Workspaces, cfg)
		rd.series = append(rd.series, s...)
		wss = append(wss, ws)
	}
	clock := end
	attr := &timedAttributor{a: StoreAttributor{Store: store}}
	rt := NewRuntime(Options{Reader: rd, Store: InventoryStore{Store: store}, Attributor: attr, Now: func() time.Time { return clock }})
	rt.Apply(plan)
	ctx := context.Background()
	runtime.GC()
	cpu0 := cpuMillis()
	commits0, _ := store.WriteCounts()
	var builds, fetches, computes []time.Duration
	const refreshes = 5
	var ages []time.Duration
	for i := 0; i < refreshes; i++ {
		// Ticks 5 s apart: each domain refreshes at its own cadence
		// (gateway every tick, WAN/OB 10 s, the rest 30 s).
		clock = end.Add(time.Duration(i) * 5 * time.Second)
		for _, ws := range wss {
			st := time.Now()
			if err := rt.Refresh(ctx, ws); err != nil {
				t.Fatal(err)
			}
			builds = append(builds, time.Since(st))
			v, _ := rt.Get(ws, true)
			fetches = append(fetches, time.Duration(v.Snapshot.FetchMillis*float64(time.Millisecond)))
			computes = append(computes, time.Duration(v.Snapshot.ComputeMillis*float64(time.Millisecond)))
			if src := parseStamp(v.Snapshot.SourceAt); !src.IsZero() {
				ages = append(ages, clock.Sub(src))
			}
		}
	}
	cpuRefresh := cpuMillis() - cpu0
	commits1, _ := store.WriteCounts()
	calls := rd.calls.Load()
	// Reads through the real HTTP handler shape (published body + age).
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, ok := rt.Get(r.URL.Query().Get("ws"), r.URL.Query().Get("v") == "1")
		if !ok {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": v})
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	var reads []time.Duration
	var bytes atomic.Int64
	for i := 0; i < 400; i++ {
		ws := wss[i%len(wss)]
		st := time.Now()
		resp, err := srv.Client().Get(srv.URL + "?ws=" + ws + "&v=" + strconv.Itoa(i%2))
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		reads = append(reads, time.Since(st))
		bytes.Store(n)
	}
	readsAdded := rd.calls.Load() - calls
	if readsAdded != 0 {
		t.Fatal("reads queried the source")
	}
	commits2, _ := store.WriteCounts()
	// Slow / timeout source: the ICMP job hangs past the request timeout;
	// the other domains still publish and the refresh stays bounded.
	rd.delay = map[string]time.Duration{"infra-dist-ping": 10 * time.Second}
	slow := NewRuntime(Options{Reader: rd, Store: InventoryStore{Store: store}, Attributor: StoreAttributor{Store: store}, RequestTimeout: 300 * time.Millisecond, Now: func() time.Time { return clock }})
	slow.Apply(Plan{Workspaces: plan.Workspaces[:1]})
	st := time.Now()
	if err := slow.Refresh(ctx, wss[0]); err != nil {
		t.Fatal(err)
	}
	slowRefresh := time.Since(st)
	sv, _ := slow.Get(wss[0], true)
	rd.delay = nil
	isolated := sv.Snapshot.Sources["gateway"].State == "partial" && sv.Snapshot.Sources["wan"].State == "ok" && sv.Snapshot.WAN.Total.Complete
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	v, _ := rt.Get(wss[0], true)
	return map[string]any{
		"devices": devices, "workspaces": len(wss), "source_series": len(rd.series),
		"refreshes": refreshes * len(wss), "prometheus_requests_per_refresh": float64(calls) / float64(refreshes*len(wss)),
		"build_ms_p50": percentile(builds, 0.5), "build_ms_p95": percentile(builds, 0.95), "build_ms_p99": percentile(builds, 0.99),
		"fetch_ms_p95_inmemory_reader": percentile(fetches, 0.95), "compute_ms_p50": percentile(computes, 0.5), "compute_ms_p95": percentile(computes, 0.95),
		"read_ms_p50": percentile(reads, 0.5), "read_ms_p95": percentile(reads, 0.95), "read_ms_p99": percentile(reads, 0.99),
		"cpu_ms_per_refresh": cpuRefresh / float64(refreshes*len(wss)), "heap_inuse_mb": float64(ms.HeapInuse) / (1 << 20),
		"sys_mb": float64(ms.Sys) / (1 << 20), "body_bytes": bytes.Load(),
		"sqlite_commits_all_refreshes": commits1 - commits0, "sqlite_commits_during_reads": commits2 - commits1,
		"reads_added_source_requests": readsAdded,
		"end_to_end_age_bound_s":      rt.o.Interval.Seconds() + percentile(builds, 0.99)/1000,
		"slow_source_refresh_ms":      float64(slowRefresh.Microseconds()) / 1000, "slow_source_domain_isolated": isolated,
		"summary_state": v.Snapshot.Summary.State, "gateways": len(v.Snapshot.Gateways),
		"attribution_reads_per_refresh": float64(attr.calls.Load()) / float64(refreshes*len(wss)),
		"attribution_ms_per_read":       float64(attr.nanos.Load()) / 1e6 / float64(max(attr.calls.Load(), 1)),
		"source_age_s_max":              maxDur(ages).Seconds(),
		"wan_lines_bound":               boundLines(v.Snapshot.WAN.Lines), "wan_continuity": v.Snapshot.WAN.Total.Continuity,
	}
}

func maxDur(d []time.Duration) time.Duration {
	var m time.Duration
	for _, x := range d {
		if x > m {
			m = x
		}
	}
	return m
}

func boundLines(ls []WANLine) int {
	n := 0
	for _, l := range ls {
		if l.Binding == BindingBound && l.In.BPS != nil {
			n++
		}
	}
	return n
}
