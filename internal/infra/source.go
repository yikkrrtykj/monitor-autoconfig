package infra

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
)

// Reader is the Prometheus access of the infrastructure domain: one
// range-vector selector evaluated at one instant, returning stored
// samples with their own scrape times (prom.Client.QueryRawSamples).
type Reader interface {
	QueryRawSamples(ctx context.Context, promql string, at time.Time) ([]prom.RawSeries, error)
}

// Query is one bounded Prometheus request of a refresh. Selectors are
// built only from validated configuration (IPv4 addresses, integers,
// validated interface names) and fixed metric and job names.
type Query struct {
	Domain string
	PromQL string
}

// allowedRawMetrics are the only metrics the infrastructure domain reads.
var allowedRawMetrics = map[string]bool{
	"ifHCInOctets": true, "ifHCOutOctets": true, "ifOperStatus": true, "ifCounterDiscontinuityTime": true, "up": true,
	"probe_success": true, "probe_icmp_duration_seconds": true, "sysHAStatus": true, "sysUpTime": true,
	"cpmCPUTotal5minRev": true, "ciscoMemoryPoolUsed": true, "ciscoMemoryPoolFree": true,
	"unpoller_device_info": true,
}

// trustedJobs are the V1 jobs whose labels the domain trusts.
var trustedJobs = map[string]bool{
	"firewall-snmp": true, "infra-fw-snmp": true, "infra-switch-ifmib": true, "infra-fw-ha-snmp": true, "infra-switch-resources": true,
	"infra-switch-snmp": true, "infra-ap-ping": true, "unifi": true,
	"infra-core-ping": true, "infra-dist-ping": true, "infra-fw-ping": true, "infra-fw-unit-ping": true,
	"infra-isp-ping": true, "infra-srv-ping": true, "custom-ping": true, "player-ping": true,
}

// alternation is an anchored regular expression matching exactly the
// given values (validated tokens, metacharacters escaped).
func alternation(values []string, ignoreCase bool) string {
	set := map[string]bool{}
	for _, v := range values {
		set[v] = true
	}
	var parts []string
	for v := range set {
		parts = append(parts, regexp.QuoteMeta(v))
	}
	sort.Strings(parts)
	re := strings.Join(parts, "|")
	if ignoreCase {
		re = "(?i:" + re + ")"
	}
	return strconv.Quote(re)
}

// selector renders {__name__=~metrics, job=job, label=~values, extra...}[window].
func selector(metrics []string, job string, matchers [][3]string, window time.Duration) (string, error) {
	for _, m := range metrics {
		if !allowedRawMetrics[m] {
			return "", fmt.Errorf("metric %s is not allowed", m)
		}
	}
	if job != "" && !trustedJobs[job] {
		return "", fmt.Errorf("job %s is not trusted", job)
	}
	parts := []string{"__name__=~" + alternation(metrics, false)}
	if job != "" {
		parts = append(parts, "job="+strconv.Quote(job))
	}
	for _, m := range matchers {
		parts = append(parts, m[0]+m[1]+m[2])
	}
	return "{" + strings.Join(parts, ",") + "}[" + strconv.Itoa(int(window/time.Second)) + "s]", nil
}

// inSet builds a label matcher name=~"a|b".
func inSet(label string, values []string, ignoreCase bool) [3]string {
	return [3]string{label, "=~", alternation(values, ignoreCase)}
}

func equal(label, value string) [3]string { return [3]string{label, "=", strconv.Quote(value)} }

// convert turns raw Prometheus series into domain series.
func convert(raw []prom.RawSeries) []Series {
	out := make([]Series, 0, len(raw))
	for _, r := range raw {
		s := Series{Labels: r.Labels}
		for _, p := range r.Samples {
			ms := int64(p.T*1000 + 0.5)
			s.Samples = append(s.Samples, Sample{At: time.UnixMilli(ms).UTC(), V: p.V})
		}
		out = append(out, s)
	}
	return out
}

// Fetch runs one query; the error is classified, never the raw text.
func Fetch(ctx context.Context, r Reader, q Query, at time.Time) ([]Series, string) {
	raw, err := r.QueryRawSamples(ctx, q.PromQL, at)
	if err != nil {
		if qe, ok := err.(*prom.QueryError); ok {
			return nil, qe.Kind
		}
		if ctx.Err() != nil {
			return nil, "timeout"
		}
		return nil, "unavailable"
	}
	return convert(raw), ""
}

// pick returns the series matching every label exactly.
func pick(all []Series, want map[string]string) []Series {
	var out []Series
	for _, s := range all {
		ok := true
		for k, v := range want {
			if s.Labels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, s)
		}
	}
	return out
}

// valueAt returns the sample of s at exactly at.
func valueAt(s []Sample, at time.Time) (float64, bool) {
	i := sort.Search(len(s), func(i int) bool { return !s[i].At.Before(at) })
	if i < len(s) && s[i].At.Equal(at) {
		return s[i].V, true
	}
	return 0, false
}

func latest(s []Sample) (Sample, bool) {
	if len(s) == 0 {
		return Sample{}, false
	}
	return s[len(s)-1], true
}

// ClientLimits are the limits of the infrastructure domain's own
// Prometheus client (never shared with the metrics API's B0 limits). One
// request carries at most every configured series of one domain (or one
// chunk of ICMP targets) over the trend window; a response beyond these
// bounds is a classified source error of that domain only.
func ClientLimits() prom.Limits {
	l := prom.DefaultLimits()
	l.Timeout, l.MaxConcurrency, l.MaxResponseBytes = 5*time.Second, 4, 64<<20
	l.MaxSeries, l.MaxSamples = 20_000, 1_000_000
	return l
}

// byTarget indexes series by job and the value of label (one pass), so a
// per-target lookup does not scan every series of the domain.
func byTarget(all []Series, label string) map[string][]Series {
	out := map[string][]Series{}
	for _, s := range all {
		k := s.Labels["job"] + "|" + s.Labels[label]
		out[k] = append(out[k], s)
	}
	return out
}
