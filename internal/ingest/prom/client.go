// Package prom is the Prometheus query base (B0-4, COLLECTION-CONTRACT
// "Prometheus 查询底座"). Prometheus stays the time series store; this
// package only issues server-defined, bounded range queries against it.
//
// Users never submit PromQL. A query names a server-side template and a
// device or port of the caller's Workspace; label selectors are generated
// from the Workspace's trusted, time-windowed bindings (management address
// and ifIndex history), never from request text.
package prom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Limits bound every query (configurable; defaults in DefaultLimits).
type Limits struct {
	Timeout          time.Duration // per Prometheus request
	MaxConcurrency   int           // global in-flight Prometheus requests
	MaxResponseBytes int64         // per Prometheus response body
	MaxRange         time.Duration
	MinStep          time.Duration
	MaxPoints        int // per series: (end-start)/step
	MaxSeries        int // per Prometheus response
	MaxSamples       int // per query result, all series
	MaxSegments      int // binding windows per query
	MaxFlights       int // distinct queries in flight at once
	MaxWaiters       int // callers waiting on one flight
	MaxRequests      int // requests admitted at once, before any database read
}

// DefaultLimits are the B0 defaults.
func DefaultLimits() Limits {
	return Limits{Timeout: 2 * time.Second, MaxConcurrency: 4, MaxResponseBytes: 8 << 20, MaxRange: 7 * 24 * time.Hour,
		MinStep: 15 * time.Second, MaxPoints: 1440, MaxSeries: 8, MaxSamples: 20_000, MaxSegments: 32, MaxFlights: 16, MaxWaiters: 64, MaxRequests: 128}
}

// Client issues range queries to one Prometheus.
type Client struct {
	base   *url.URL
	http   *http.Client
	limits Limits
	slots  chan struct{}
	// Requests counts HTTP requests sent (observability and tests).
	requests countingInt
	// lookback is sent with every query (B0-R09) so Prometheus uses the
	// same lookback the attribution rules assume, whatever its own
	// --query.lookback-delta.
	lookback time.Duration
}

// setLookback adds the explicit lookback_delta parameter.
func (c *Client) setLookback(form url.Values) {
	if c.lookback > 0 {
		form.Set("lookback_delta", strconv.FormatInt(c.lookback.Milliseconds(), 10)+"ms")
	}
}

// NewClient returns a client for base (validated by config: loopback only).
func NewClient(base string, limits Limits) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid Prometheus URL")
	}
	if limits.MaxConcurrency <= 0 {
		limits.MaxConcurrency = 1
	}
	transport := &http.Transport{Proxy: nil, MaxIdleConnsPerHost: limits.MaxConcurrency, IdleConnTimeout: 30 * time.Second,
		ResponseHeaderTimeout: limits.Timeout}
	return &Client{base: u, limits: limits, slots: make(chan struct{}, limits.MaxConcurrency),
		http: &http.Client{Transport: transport, Timeout: limits.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Sample is one point.
type Sample struct {
	T float64 `json:"t"` // Unix seconds
	V float64 `json:"v"`
}

// RawSeries is one returned series.
type RawSeries struct {
	Labels  map[string]string
	Samples []Sample
	Invalid int // NaN or infinite values dropped (never shown as numbers)
}

// QueryError classifies a failed Prometheus request.
type QueryError struct {
	Kind   string // unavailable, timeout, too_large, too_many_series, bad_response, rejected, busy
	Detail string
}

func (e *QueryError) Error() string { return "prometheus " + e.Kind + ": " + e.Detail }

func qerr(kind, format string, args ...any) error {
	return &QueryError{Kind: kind, Detail: fmt.Sprintf(format, args...)}
}

// acquire takes a global slot or fails when ctx ends first (busy).
func (c *Client) acquire(ctx context.Context) (func(), error) {
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots }, nil
	case <-ctx.Done():
		return nil, qerr("busy", "no query slot before the deadline")
	}
}

type apiResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
			Value  []any             `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// QueryRange runs one bounded range query.
func (c *Client) QueryRange(ctx context.Context, promql string, start, end time.Time, step time.Duration) ([]RawSeries, error) {
	ctx, cancel := context.WithTimeout(ctx, c.limits.Timeout)
	defer cancel()
	release, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	form := url.Values{}
	form.Set("query", promql)
	form.Set("start", promTime(start))
	form.Set("end", promTime(end))
	form.Set("step", strconv.FormatInt(int64(step/time.Second), 10))
	c.setLookback(form)
	// Prometheus' own per-query timeout, slightly below ours.
	form.Set("timeout", strconv.FormatInt(max(c.limits.Timeout.Milliseconds()-100, 100), 10)+"ms")
	return c.post(ctx, "query_range", form, "matrix")
}

// QueryInstant evaluates promql at one instant (vector result).
func (c *Client) QueryInstant(ctx context.Context, promql string, at time.Time) ([]RawSeries, error) {
	ctx, cancel := context.WithTimeout(ctx, c.limits.Timeout)
	defer cancel()
	release, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	form := url.Values{}
	form.Set("query", promql)
	form.Set("time", promTime(at))
	c.setLookback(form)
	form.Set("timeout", strconv.FormatInt(max(c.limits.Timeout.Milliseconds()-100, 100), 10)+"ms")
	return c.post(ctx, "query", form, "vector")
}

// QueryRawSamples evaluates a range-vector selector at one instant and
// returns the stored samples with their own scrape timestamps (matrix
// result): no lookback repetition and no evaluation-grid alignment. The
// infrastructure domain (B2) reads raw counters, probe results and HA
// states this way so every value keeps its real source sample time.
func (c *Client) QueryRawSamples(ctx context.Context, promql string, at time.Time) ([]RawSeries, error) {
	ctx, cancel := context.WithTimeout(ctx, c.limits.Timeout)
	defer cancel()
	release, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	form := url.Values{}
	form.Set("query", promql)
	form.Set("time", promTime(at))
	form.Set("timeout", strconv.FormatInt(max(c.limits.Timeout.Milliseconds()-100, 100), 10)+"ms")
	return c.post(ctx, "query", form, "matrix")
}

// Requests returns the number of HTTP requests sent.
func (c *Client) Requests() int64 { return c.requests.load() }

// promTime is a Prometheus timestamp with millisecond precision (the
// precision of Prometheus samples).
func promTime(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', 3, 64)
}

func (c *Client) post(ctx context.Context, api string, form url.Values, resultType string) ([]RawSeries, error) {
	endpoint := c.base.JoinPath("api", "v1", api)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.requests.add()
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return nil, qerr("timeout", "no response within %s", c.limits.Timeout)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, qerr("unavailable", "%v", redactURL(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.limits.MaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, qerr("timeout", "response not complete within %s", c.limits.Timeout)
		}
		return nil, qerr("unavailable", "reading the response failed")
	}
	if int64(len(body)) > c.limits.MaxResponseBytes {
		return nil, qerr("too_large", "response exceeds %d bytes", c.limits.MaxResponseBytes)
	}
	var parsed apiResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		switch {
		case resp.StatusCode >= 500:
			return nil, qerr("unavailable", "HTTP %d", resp.StatusCode)
		case resp.StatusCode >= 400:
			return nil, qerr("rejected", "HTTP %d", resp.StatusCode)
		}
		return nil, qerr("bad_response", "HTTP %d with an unparseable body", resp.StatusCode)
	}
	if parsed.Status != "success" {
		kind := "rejected"
		if parsed.ErrorType == "timeout" || parsed.ErrorType == "canceled" {
			kind = "timeout"
		} else if resp.StatusCode >= 500 {
			kind = "unavailable"
		}
		return nil, qerr(kind, "%s: %s", parsed.ErrorType, truncate(parsed.Error, 200))
	}
	if parsed.Data.ResultType != resultType {
		return nil, qerr("bad_response", "result type %q", parsed.Data.ResultType)
	}
	if len(parsed.Data.Result) > c.limits.MaxSeries {
		return nil, qerr("too_many_series", "%d series (limit %d)", len(parsed.Data.Result), c.limits.MaxSeries)
	}
	out := make([]RawSeries, 0, len(parsed.Data.Result))
	for _, r := range parsed.Data.Result {
		s := RawSeries{Labels: r.Metric}
		values := r.Values
		if resultType == "vector" {
			if len(r.Value) != 2 {
				return nil, qerr("bad_response", "malformed sample")
			}
			values = [][2]any{{r.Value[0], r.Value[1]}}
		}
		for _, pair := range values {
			t, ok1 := pair[0].(float64)
			text, ok2 := pair[1].(string)
			if !ok1 || !ok2 {
				return nil, qerr("bad_response", "malformed sample")
			}
			v, err := strconv.ParseFloat(text, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				s.Invalid++
				continue
			}
			s.Samples = append(s.Samples, Sample{T: t, V: v})
		}
		out = append(out, s)
	}
	return out, nil
}

// redactURL keeps transport errors free of the full query string.
func redactURL(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Op + " " + ue.Err.Error()
	}
	return err.Error()
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
