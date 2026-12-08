package dhcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../librenms+grafana/tests/fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// section returns the output of one command in a recorded session.
func section(all, cmd string) string {
	i := strings.Index(all, "#"+cmd)
	if i < 0 {
		return ""
	}
	rest := all[i+len(cmd)+1:]
	if j := strings.Index(rest, "C3850-CORE#"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func TestParseCiscoV1Fixture(t *testing.T) {
	pool := fixture(t, "c3850_dhcp_pool_sanitized.txt")
	aux := fixture(t, "c3850_dhcp_aux_sanitized.txt")
	pools := ParseCiscoPools(section(pool, "show ip dhcp pool"))
	if len(pools) < 3 {
		t.Fatalf("pools: %d", len(pools))
	}
	p := pools[0]
	// V1: usable = 254-154 = 100, available = 100-66 = 34, 66 %.
	if p.Name != "PLAYER-A" || p.Range != "198.18.0.1 - 198.18.0.254" || p.Total != 254 || p.Leased != 66 || p.Excluded != 154 || p.Available != 34 || p.Utilization != 66 || p.Level != LevelGood {
		t.Fatalf("pool: %+v", p)
	}
	if c := ParseCiscoConflicts(section(aux, "show ip dhcp conflict")); len(c) != 0 {
		t.Fatalf("no conflicts expected: %v", c)
	}
	st := ParseCiscoStatistics(section(aux, "show ip dhcp server statistics"))
	if st.AutomaticBindings != 171 || st.ExpiredBindings != 23 {
		t.Fatalf("stats: %+v", st)
	}
	ex := ParseCiscoExcluded(section(aux, "show running-config | include ^ip dhcp excluded-address"))
	if len(ex) != 154+36 || ex[0] != "198.18.0.101" {
		t.Fatalf("excluded: %d %v", len(ex), ex[:2])
	}
	AttachPoolAddresses(pools, ex, []string{"198.18.1.7"})
	if len(pools[0].ExcludedAddresses) != 154 || len(pools[1].ExcludedAddresses) != 36 {
		t.Fatalf("attach: %d %d", len(pools[0].ExcludedAddresses), len(pools[1].ExcludedAddresses))
	}
	// A conflict inside a pool marks it for attention (V1 filter).
	if len(pools[1].Conflicts) != 1 || pools[1].Level != LevelWarn {
		t.Fatalf("conflict: %+v", pools[1])
	}
}

func TestParseLevelsAndBounds(t *testing.T) {
	for _, c := range []struct {
		leased, excluded int
		want             string
	}{{80, 0, LevelGood}, {204, 0, LevelWarn}, {229, 0, LevelBad}, {0, 254, LevelGood}} {
		p := Pool{Total: 254, Leased: c.leased, Excluded: c.excluded}
		finish(&p)
		if p.Level != c.want {
			t.Fatalf("%+v want %s", p, c.want)
		}
	}
	// A pathological exclusion range is refused, not expanded.
	if ex := ParseCiscoExcluded("ip dhcp excluded-address 10.0.0.0 10.2.0.0\nip dhcp excluded-address 10.9.0.5"); len(ex) != 1 {
		t.Fatalf("huge range expanded: %d", len(ex))
	}
	b := ParseCiscoBindings("Bonding Table\n10.0.0.5  0100.1122.3344.55  Dec 08 2026 10:00 AM  Automatic  Active  Vlan10\n10.0.0.5 dup\ngarbage")
	if len(b) != 1 || !strings.Contains(b[0].Detail, "Automatic") {
		t.Fatalf("bindings: %+v", b)
	}
	a := ParseCiscoARP("Internet  10.0.0.9  3  aabb.ccdd.eeff  ARPA  Vlan10\nInternet  10.0.0.8  0  Incomplete  ARPA")
	if len(a) != 1 || a[0].Detail != "ARP aabb.ccdd.eeff · Vlan10" {
		t.Fatalf("arp: %+v", a)
	}
}

// fakeCisco is a Telnet server speaking the IOS dialogue over real TCP:
// option negotiation, Username/Password, user-level prompt, enable and
// --More-- paging.
type fakeCisco struct {
	ln       net.Listener
	password string
	enable   string
	outputs  map[string]string
	sessions atomic.Int32
	neg      atomic.Int32 // option replies received
	hang     bool
}

func startCisco(t *testing.T, f *fakeCisco) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.ln = ln
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.sessions.Add(1)
			go f.serve(c)
		}
	}()
	return ln.Addr().String()
}

func (f *fakeCisco) serve(c net.Conn) {
	defer c.Close()
	if f.hang {
		time.Sleep(3 * time.Second)
		return
	}
	r := bufio.NewReader(c)
	// IAC WILL ECHO, IAC DO NAWS, a subnegotiation and an escaped 0xFF.
	c.Write([]byte{tIAC, tWILL, 1, tIAC, tDO, 31, tIAC, tSB, 24, 1, tIAC, tSE})
	c.Write([]byte("\r\nUser Access Verification\r\n\r\nUsername: "))
	line := func() string {
		var b []byte
		for {
			x, err := r.ReadByte()
			if err != nil {
				return ""
			}
			if x == tIAC {
				cmd, _ := r.ReadByte()
				r.ReadByte()
				if cmd == tWONT || cmd == tDONT {
					f.neg.Add(1)
				}
				continue
			}
			if x == '\n' {
				return strings.TrimRight(string(b), "\r")
			}
			b = append(b, x)
		}
	}
	if line() != "admin" {
		c.Write([]byte("\r\n% Login invalid\r\n"))
		return
	}
	c.Write([]byte("Password: "))
	if line() != f.password {
		c.Write([]byte("\r\n% Authentication failed\r\n"))
		return
	}
	prompt := "C3850-CORE>"
	c.Write([]byte("\r\n" + prompt))
	for {
		cmd := line()
		if cmd == "" || cmd == "exit" {
			return
		}
		switch {
		case cmd == "enable":
			c.Write([]byte("\r\nPassword: "))
			if line() == f.enable {
				prompt = "C3850-CORE#"
			} else {
				c.Write([]byte("\r\n% Bad passwords\r\n"))
			}
			c.Write([]byte("\r\n" + prompt))
			continue
		case cmd == " ":
			continue
		}
		out, ok := f.outputs[cmd]
		if !ok {
			out = "                 ^\r\n% Invalid input detected at '^' marker.\r\n"
		}
		c.Write([]byte(cmd + "\r\n"))
		// Page long output: the client must answer --More-- with a space.
		lines := strings.Split(out, "\n")
		for i, l := range lines {
			c.Write([]byte(strings.TrimRight(l, "\r") + "\r\n"))
			if i > 0 && i%20 == 0 && i < len(lines)-1 {
				c.Write([]byte(" --More-- "))
				for {
					x, err := r.ReadByte()
					if err != nil || x == ' ' {
						break
					}
				}
				c.Write([]byte("\b\b\b\b\b\b\b\b\b\b"))
			}
		}
		c.Write([]byte(prompt))
	}
}

func ciscoOutputs(t *testing.T) map[string]string {
	pool := fixture(t, "c3850_dhcp_pool_sanitized.txt")
	aux := fixture(t, "c3850_dhcp_aux_sanitized.txt")
	return map[string]string{
		"terminal length 0":              "",
		"show ip dhcp pool":              section(pool, "show ip dhcp pool"),
		"show ip dhcp conflict":          "IP address        Detection method   Detection time          VRF\n198.18.0.77       Ping               Dec 08 2026 10:00 AM\n",
		"show ip dhcp server statistics": section(aux, "show ip dhcp server statistics"),
		"show running-config | include ^ip dhcp excluded-address": section(aux, "show running-config | include ^ip dhcp excluded-address"),
		"show ip dhcp binding": "IP address  Client-ID  Lease expiration  Type  State  Interface\n198.18.0.11  0100.1122.3344.55  Dec 08 2026 10:00 AM  Automatic  Active  Vlan10\n",
		"show ip arp":          "Protocol  Address  Age (min)  Hardware Addr  Type  Interface\nInternet  198.18.0.150  3  aabb.ccdd.eeff  ARPA  Vlan10\n",
		"show privilege":       "Current privilege level is 15",
	}
}

func provider(cfg Config, fp *string) Provider {
	return func(context.Context, string) (Config, string, error) { return cfg, *fp, nil }
}

func ciscoCfg(addr string) Config {
	host, port, _ := net.SplitHostPort(addr)
	p := 0
	for _, ch := range port {
		p = p*10 + int(ch-'0')
	}
	return Config{Kind: KindCiscoTelnet, Address: host, Port: p, Credentials: Credentials{Username: "admin", Password: "pw", EnablePassword: "en"}}
}

func TestCiscoTelnetRealProtocol(t *testing.T) {
	f := &fakeCisco{password: "pw", enable: "en", outputs: ciscoOutputs(t)}
	// A long binding table exercises --More-- paging.
	var b strings.Builder
	b.WriteString("IP address  Client-ID\n")
	for i := 1; i <= 70; i++ {
		b.WriteString("198.18.0." + strconv.Itoa(i) + "  0100.1122.3344." + strconv.Itoa(i) + "  Automatic  Active\n")
	}
	f.outputs["show ip dhcp binding"] = b.String()
	addr := startCisco(t, f)
	fp := "r1"
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	s := &Service{
		Provider: provider(ciscoCfg(addr), &fp),
		Now:      func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return now },
		Step:     2 * time.Second,
		Total:    10 * time.Second,
	}
	advance := func(d time.Duration) { clkMu.Lock(); now = now.Add(d); clkMu.Unlock() }

	v, err := s.Dashboard(context.Background(), "ws", false)
	if err != nil || v.State != "valid" || v.Dashboard == nil {
		t.Fatalf("dashboard: %+v %v", v, err)
	}
	d := v.Dashboard
	if d.Summary.PoolCount < 3 || d.Pools[0].Leased != 66 || len(d.Conflicts) != 1 || d.Conflicts[0] != "198.18.0.77" || d.Pools[0].Level != LevelWarn {
		t.Fatalf("dashboard data: %+v", d.Pools[0])
	}
	if f.neg.Load() < 2 {
		t.Fatalf("telnet options not refused: %d", f.neg.Load())
	}
	if _, err := s.Leases(context.Background(), "ws"); CodeOf(err) != ErrRateLimited {
		t.Fatalf("leases within 30s should rate limit, got %v", err)
	} else if de, ok := err.(*Error); !ok || de.RetryAfterSeconds <= 0 {
		t.Fatalf("expected RetryAfterSeconds > 0, got %+v", err)
	}
	advance(31 * time.Second)
	l, err := s.Leases(context.Background(), "ws")
	if err != nil || len(l.Bindings) != 70 || len(l.ARP) != 1 {
		t.Fatalf("leases: %d %d %v", len(l.Bindings), len(l.ARP), err)
	}
	if _, err := s.Test(context.Background(), "ws"); CodeOf(err) != ErrRateLimited {
		t.Fatalf("test within 30s should rate limit, got %v", err)
	}
	advance(31 * time.Second)
	tr, err := s.Test(context.Background(), "ws")
	if err != nil || !tr.Privileged || tr.PrivilegeLevel == nil || *tr.PrivilegeLevel != 15 {
		t.Fatalf("test: %+v %v", tr, err)
	}
}

func TestCiscoFailures(t *testing.T) {
	f := &fakeCisco{password: "pw", enable: "en", outputs: ciscoOutputs(t)}
	addr := startCisco(t, f)
	cfg := ciscoCfg(addr)
	for name, c := range map[string]struct {
		mut  func(*Config)
		code string
	}{
		"wrong password": {func(c *Config) { c.Credentials.Password = "nope" }, ErrLoginRejected},
		"wrong enable":   {func(c *Config) { c.Credentials.EnablePassword = "nope" }, ErrEnableFailed},
		"no password":    {func(c *Config) { c.Credentials.Password = "" }, ErrNoPassword},
		"no username":    {func(c *Config) { c.Credentials.Username = "" }, ErrNoUsername},
	} {
		cc := cfg
		c.mut(&cc)
		fp := name
		s := &Service{Provider: provider(cc, &fp), Step: time.Second, Total: 5 * time.Second}
		v, err := s.Dashboard(context.Background(), "ws", false)
		if err != nil || v.State != "error" || v.Error != c.code || v.Dashboard != nil {
			t.Fatalf("%s: %+v %v", name, v, err)
		}
	}
	// Unsupported pool command fails closed with a code, never empty pools.
	f2 := &fakeCisco{password: "pw", enable: "en", outputs: map[string]string{"terminal length 0": ""}}
	fp := "x"
	s := &Service{Provider: provider(ciscoCfg(startCisco(t, f2)), &fp), Step: time.Second, Total: 5 * time.Second}
	if v, _ := s.Dashboard(context.Background(), "ws", false); v.Error != ErrUnsupported {
		t.Fatalf("unsupported: %+v", v)
	}
	// A silent device times out within the step budget.
	f3 := &fakeCisco{hang: true}
	s = &Service{Provider: provider(ciscoCfg(startCisco(t, f3)), &fp), Step: 300 * time.Millisecond, Total: time.Second}
	start := time.Now()
	if v, _ := s.Dashboard(context.Background(), "ws", false); v.Error != ErrTimeout {
		t.Fatalf("timeout: %+v", v)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout not bounded: %v", time.Since(start))
	}
}

func TestServiceCacheIntervalAndFreshness(t *testing.T) {
	var n atomic.Int32
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var failNext error
	var mu sync.Mutex
	fp := "r1"
	s := &Service{Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }}
	s.Provider = provider(Config{Kind: KindKea, URL: "http://x", RefreshSeconds: 60}, &fp)
	read := func(force bool) View {
		t.Helper()
		// Replace the network reader by the stub through a Kea server.
		v, err := s.Dashboard(context.Background(), "ws", force)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	srv := keaServer(t, &n, &failNext)
	s.Provider = provider(Config{Kind: KindKea, URL: srv, RefreshSeconds: 60}, &fp)
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	if v := read(false); v.State != "valid" || v.Cached || n.Load() != 1 {
		t.Fatalf("first: %+v %d", v, n.Load())
	}
	advance(20 * time.Second)
	// Forced refresh inside the 30 s floor reuses the cache.
	if v := read(true); !v.Cached || n.Load() != 1 {
		t.Fatalf("force inside floor: %+v %d", v, n.Load())
	}
	advance(15 * time.Second) // 35 s: past the floor, inside 55 s cache
	if v := read(false); !v.Cached || n.Load() != 1 {
		t.Fatalf("normal read inside cache: %d", n.Load())
	}
	if v := read(true); v.Cached || n.Load() != 2 {
		t.Fatalf("force past floor: %+v %d", v, n.Load())
	}
	// A failed read keeps the last good value, marked stale with the code.
	advance(61 * time.Second)
	failNext = errors.New("boom")
	v := read(false)
	if v.State != "stale" || v.Dashboard == nil || v.Error == "" || n.Load() != 3 {
		t.Fatalf("failure: %+v %d", v, n.Load())
	}
	// After a failure only the 30 s floor holds the next attempt.
	failNext = nil
	advance(10 * time.Second)
	if v := read(false); v.State != "stale" || n.Load() != 3 {
		t.Fatalf("retry inside floor: %+v %d", v, n.Load())
	}
	advance(21 * time.Second)
	if v := read(false); v.State != "valid" {
		t.Fatalf("recovered: %+v", v)
	}
	advance(181 * time.Second)
	s.Provider = provider(Config{Kind: KindKea, URL: srv, RefreshSeconds: 60}, &fp)
	failNext = errors.New("down")
	if v := read(false); v.State != "stale" {
		t.Fatalf("expired: %+v", v)
	}
	// A configuration change never shows the previous source's pools, and
	// still respects the 30 s per-device cooldown before dialing again.
	fp = "r2"
	failNext = errors.New("down")
	if _, err := s.Dashboard(context.Background(), "ws", false); CodeOf(err) != ErrRateLimited {
		t.Fatalf("config change inside cooldown expected rate limit, got %v", err)
	}
	advance(31 * time.Second)
	if v := read(false); v.Dashboard != nil || v.State != "error" {
		t.Fatalf("config change kept old data: %+v", v)
	}
}

func keaServer(t *testing.T, n *atomic.Int32, failNext *error) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Command string   `json:"command"`
			Service []string `json:"service"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if u, p, ok := r.BasicAuth(); ok && (u != "kea" || p != "secret") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if len(req.Service) != 1 || req.Service[0] != "dhcp4" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Command {
		case "config-get":
			n.Add(1)
			if *failNext != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Write([]byte(`[{"result":0,"arguments":{"Dhcp4":{"subnet4":[
				{"id":1,"subnet":"10.10.0.0/24","pools":[{"pool":"10.10.0.10 - 10.10.0.209"}],"user-context":{"name":"PLAYERS"}},
				{"id":2,"subnet":"10.20.0.0/24","pools":[{"pool":"10.20.0.0/25"}]}]}}}]`))
		case "stat-lease4-get":
			w.Write([]byte(`[{"result":0,"arguments":{"result-set":{"columns":["subnet-id","total-addresses","cumulative-assigned-addresses","assigned-addresses","declined-addresses"],
				"rows":[[1,200,500,185,2],[2,128,3,3,0]]}}}]`))
		case "lease4-get-all":
			w.Write([]byte(`[{"result":0,"arguments":{"leases":[{"ip-address":"10.10.0.11","hw-address":"aa:bb:cc:dd:ee:ff","hostname":"pc-1","state":0,"cltt":1700000000,"valid-lft":3600},{"ip-address":"10.10.0.12","state":1}]}}]`))
		case "version-get":
			w.Write([]byte(`[{"result":0,"text":"2.6.1"}]`))
		default:
			w.Write([]byte(`[{"result":2,"text":"not supported"}]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestKeaControlAgent(t *testing.T) {
	var n atomic.Int32
	var failNext error
	url := keaServer(t, &n, &failNext)
	fp := "k"
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	s := &Service{
		Provider: provider(Config{Kind: KindKea, URL: url, Credentials: Credentials{Username: "kea", Password: "secret"}}, &fp),
		Now:      func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return now },
	}
	advance := func(d time.Duration) { clkMu.Lock(); now = now.Add(d); clkMu.Unlock() }

	v, err := s.Dashboard(context.Background(), "ws", false)
	if err != nil || v.State != "valid" {
		t.Fatalf("%+v %v", v, err)
	}
	d := v.Dashboard
	if len(d.Pools) != 2 || d.Pools[0].Name != "PLAYERS" || d.Pools[0].Range != "10.10.0.10 - 10.10.0.209" || d.Pools[0].Leased != 185 || d.Pools[0].Declined != 2 || d.Pools[0].Available != 13 || d.Pools[0].Level != LevelBad {
		t.Fatalf("kea pool: %+v", d.Pools[0])
	}
	if d.Pools[1].Range != "10.20.0.0 - 10.20.0.127" {
		t.Fatalf("prefix pool: %+v", d.Pools[1])
	}
	if _, err := s.Leases(context.Background(), "ws"); CodeOf(err) != ErrRateLimited {
		t.Fatalf("kea leases within 30s should rate limit, got %v", err)
	}
	advance(31 * time.Second)
	l, err := s.Leases(context.Background(), "ws")
	if err != nil || len(l.Bindings) != 1 || !strings.Contains(l.Bindings[0].Detail, "aa:bb:cc:dd:ee:ff") {
		t.Fatalf("kea leases: %+v %v", l, err)
	}
	// Wrong credentials are a login rejection, not empty pools.
	fp = "k2"
	s.Provider = provider(Config{Kind: KindKea, URL: url, Credentials: Credentials{Username: "kea", Password: "bad"}}, &fp)
	advance(31 * time.Second)
	if v, err := s.Dashboard(context.Background(), "ws", false); err != nil || v.Error != ErrLoginRejected || v.Dashboard != nil {
		t.Fatalf("auth: %+v %v", v, err)
	}
}

func TestServiceSingleSessionPerWorkspace(t *testing.T) {
	var n atomic.Int32
	block := make(chan struct{})
	fp := "r"
	s := &Service{}
	// Two concurrent readers of one Workspace: one device session; the
	// second reader is told busy (nothing cached yet).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "config-get") {
			w.Write([]byte(`[{"result":3,"text":"empty"}]`))
			return
		}
		n.Add(1) // one device session = one config-get
		<-block
		w.Write([]byte(`[{"result":0,"arguments":{"Dhcp4":{"subnet4":[]}}}]`))
	}))
	defer srv.Close()
	s.Provider = provider(Config{Kind: KindKea, URL: srv.URL}, &fp)
	done := make(chan View)
	go func() { v, _ := s.Dashboard(context.Background(), "ws", false); done <- v }()
	for n.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	// The second reader neither opens a session nor reports success.
	if v, err := s.Dashboard(context.Background(), "ws", true); err != nil || v.State != "unknown" || !v.Refreshing || v.Dashboard != nil {
		t.Fatalf("second concurrent read: %+v %v", v, err)
	}
	if _, err := s.Leases(context.Background(), "ws"); CodeOf(err) != ErrBusy {
		t.Fatalf("lease read during pool read: %v", err)
	}
	close(block)
	<-done
	if n.Load() != 1 {
		t.Fatalf("sessions: %d", n.Load())
	}
}

func TestValidate(t *testing.T) {
	if got := Validate(KindCiscoTelnet, "10.0.0.1", 23, "", "admin", 60); len(got) != 0 {
		t.Fatal(got)
	}
	if got := Validate(KindCiscoTelnet, "core.example", 70000, "", "a\nb", 5); len(got) != 4 {
		t.Fatal(got)
	}
	if got := Validate(KindKea, "", 0, "http://u:p@kea:8000/", "", 0); len(got) != 1 {
		t.Fatal(got)
	}
	if got := Validate("dhcpd", "", 0, "", "", 0); len(got) != 1 {
		t.Fatal(got)
	}
}
