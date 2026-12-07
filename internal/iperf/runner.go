package iperf

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os/exec"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Task states.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateComplete  = "complete"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// Output bounds of one iperf3 process.
const (
	maxStdout = 8 << 20
	maxStderr = 64 << 10
)

// Defaults of the instance runtime.
const (
	DefaultTotal          = 90 * time.Second
	DefaultConnectTimeout = 3 * time.Second
	DefaultResolveTimeout = 3 * time.Second
)

// Task is one test as the API reports it.
type Task struct {
	ID             string   `json:"task_id"`
	Workspace      string   `json:"-"`
	Actor          string   `json:"-"`
	State          string   `json:"state"`
	Phase          string   `json:"phase"`
	Direction      string   `json:"direction,omitempty"`
	DirectionIndex int      `json:"direction_index"`
	DirectionTotal int      `json:"direction_total"`
	CurrentPort    int      `json:"current_port,omitempty"`
	Attempt        int      `json:"attempt"`
	TotalAttempts  int      `json:"total_attempts"`
	Percent        float64  `json:"percent"`
	Message        string   `json:"message,omitempty"`
	Attempts       []string `json:"attempts,omitempty"`
	Server         string   `json:"server"`
	Label          string   `json:"label,omitempty"`
	Address        string   `json:"address,omitempty"`
	RequestedPorts string   `json:"requested_ports"`
	Duration       int      `json:"duration"`
	Parallel       int      `json:"parallel"`
	Results        []Result `json:"results"`
	StartedAt      string   `json:"started_at"`
	FinishedAt     string   `json:"finished_at,omitempty"`
	ElapsedSeconds float64  `json:"elapsed_seconds"`
	MaxSeconds     int      `json:"max_seconds"`

	started time.Time
	phaseAt time.Time // start of the current attempt (live progress)
}

// Resolver resolves a host name (tests replace it).
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// Exec runs one iperf3 process with the argument vector and returns its
// bounded output (tests replace it).
type Exec func(ctx context.Context, path string, args []string) (stdout, stderr []byte, err error)

// AuditFunc records start, stop and outcome.
type AuditFunc func(ctx context.Context, actor, ws, action, object, result string, detail map[string]any)

// Runner runs iPerf3 tests: one at a time for the instance.
type Runner struct {
	Path    string // iperf3 binary (instance configuration)
	Total   time.Duration
	Connect time.Duration
	Resolve Resolver
	Exec    Exec
	Audit   AuditFunc
	Now     func() time.Time

	mu      sync.Mutex
	active  *Task
	cancel  context.CancelFunc
	done    chan struct{}
	tasks   map[string]*Task // recent tasks (bounded)
	history map[string][]*Task
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) total() time.Duration {
	if r.Total > 0 {
		return r.Total
	}
	return DefaultTotal
}

// limitedBuffer keeps at most n bytes and reports overflow.
type limitedBuffer struct {
	bytes.Buffer
	n    int
	over bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.n - b.Len(); room < len(p) {
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		b.over = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// ExecCommand is the production Exec: the binary run directly with its
// argument vector, killed when ctx ends.
func ExecCommand(ctx context.Context, path string, args []string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.WaitDelay = 2 * time.Second
	out, errb := &limitedBuffer{n: maxStdout}, &limitedBuffer{n: maxStderr}
	cmd.Stdout, cmd.Stderr = out, errb
	err := cmd.Run()
	if out.over {
		return nil, errb.Bytes(), errors.New("output too large")
	}
	return out.Bytes(), errb.Bytes(), err
}

// SystemResolver resolves with the system resolver.
func SystemResolver(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// vet resolves the target once and returns the address to test.
func (r *Runner) vet(ctx context.Context, s Settings, host string) (netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		if !s.AllowInternal && !Public(a) {
			return netip.Addr{}, fail(ErrTargetInternal, "")
		}
		return a.Unmap(), nil
	}
	resolve := r.Resolve
	if resolve == nil {
		resolve = SystemResolver
	}
	c, cancel := context.WithTimeout(ctx, DefaultResolveTimeout)
	defer cancel()
	addrs, err := resolve(c, host)
	if err != nil || len(addrs) == 0 {
		return netip.Addr{}, fail(ErrResolve, "")
	}
	// Every answer must be allowed: a name with one internal answer is
	// refused (V1), and the first IPv4 (else first) vetted answer is used.
	var pick netip.Addr
	for _, a := range addrs {
		a = a.Unmap()
		if !s.AllowInternal && !Public(a) {
			return netip.Addr{}, fail(ErrTargetInternal, "")
		}
		if !pick.IsValid() || (a.Is4() && !pick.Is4()) {
			pick = a
		}
	}
	return pick, nil
}

func newID(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("iperf-%d-%s", now.Unix(), hex.EncodeToString(b))
}

// Start validates and starts a test for ws on behalf of actor.
func (r *Runner) Start(ctx context.Context, ws, actor string, s Settings, req Request) (Task, error) {
	c, err := Check(s, req)
	if err != nil {
		return Task{}, err
	}
	addr, err := r.vet(ctx, s, c.Server)
	if err != nil {
		return Task{}, err
	}
	r.mu.Lock()
	if r.active != nil {
		r.mu.Unlock()
		return Task{}, fail(ErrBusy, "")
	}
	now := r.now()
	ports := strconv.Itoa(c.Ports[0])
	if len(c.Ports) > 1 {
		ports += "-" + strconv.Itoa(c.Ports[len(c.Ports)-1])
	}
	t := &Task{ID: newID(now), Workspace: ws, Actor: actor, State: StateQueued, Phase: "preparing", Server: c.Server, Label: c.Label,
		Address: addr.String(), RequestedPorts: ports, Duration: c.Duration, Parallel: c.Parallel, Results: []Result{},
		DirectionTotal: len(c.Reverse), TotalAttempts: len(c.Ports), StartedAt: timefmt.Format(now), MaxSeconds: int(r.total() / time.Second), started: now}
	runCtx, cancel := context.WithTimeout(context.Background(), r.total())
	r.active, r.cancel, r.done = t, cancel, make(chan struct{})
	if r.tasks == nil {
		r.tasks, r.history = map[string]*Task{}, map[string][]*Task{}
	}
	r.tasks[t.ID] = t
	snap := r.snapshot(t)
	done := r.done
	r.mu.Unlock()
	r.audit(ctx, actor, ws, "diagnostics.iperf.start", t.ID, "success", map[string]any{"server": c.Server, "address": t.Address,
		"ports": ports, "duration": c.Duration, "parallel": c.Parallel, "direction": c.Direction})
	go r.run(runCtx, cancel, done, t, c, addr)
	return snap, nil
}

func (r *Runner) audit(ctx context.Context, actor, ws, action, object, result string, detail map[string]any) {
	if r.Audit != nil {
		r.Audit(context.WithoutCancel(ctx), actor, ws, action, object, result, detail)
	}
}

func (r *Runner) update(t *Task, fn func(*Task)) {
	r.mu.Lock()
	fn(t)
	r.mu.Unlock()
}

func (r *Runner) run(ctx context.Context, cancel context.CancelFunc, done chan struct{}, t *Task, c Checked, addr netip.Addr) {
	defer close(done)
	defer cancel()
	state, msg := StateComplete, ""
	preferred := append([]int(nil), c.Ports...)
	for i, reverse := range c.Reverse {
		dir := "upload"
		if reverse {
			dir = "download"
		}
		res, err := r.direction(ctx, t, c, addr, preferred, reverse, i)
		if err != nil {
			state, msg = StateFailed, CodeOf(err)
			if msg == "" {
				msg = err.Error()
			}
			if errors.Is(ctx.Err(), context.Canceled) {
				state, msg = StateCancelled, "stopped"
			} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				msg = ErrDeadline
			}
			break
		}
		res.Direction = dir
		r.update(t, func(t *Task) {
			t.Results = append(t.Results, res)
			t.Percent = float64(int(float64(i+1)/float64(len(c.Reverse))*1000)) / 10
		})
		// The next direction tries the working port first (V1).
		preferred = append([]int{res.Port}, without(c.Ports, res.Port)...)
	}
	end := r.now()
	r.mu.Lock()
	t.State, t.Message = state, msg
	t.Phase = state
	if state == StateComplete {
		t.Percent = 100
	}
	t.FinishedAt = timefmt.Format(end)
	t.ElapsedSeconds = float64(end.Sub(t.started).Milliseconds()) / 1000
	r.history[t.Workspace] = append([]*Task{t}, r.history[t.Workspace]...)
	if len(r.history[t.Workspace]) > HistoryLimit {
		r.history[t.Workspace] = r.history[t.Workspace][:HistoryLimit]
	}
	r.prune()
	r.active, r.cancel = nil, nil
	r.mu.Unlock()
	result := "success"
	if state != StateComplete {
		result = "failure"
	}
	r.audit(context.Background(), t.Actor, t.Workspace, "diagnostics.iperf.finish", t.ID, result, map[string]any{"state": state, "message": msg, "results": len(t.Results)})
}

// prune keeps the active task, the histories and at most 20 others.
func (r *Runner) prune() {
	keep := map[string]bool{}
	for _, h := range r.history {
		for _, t := range h {
			keep[t.ID] = true
		}
	}
	if r.active != nil {
		keep[r.active.ID] = true
	}
	var others []*Task
	for id, t := range r.tasks {
		if !keep[id] {
			others = append(others, t)
		}
	}
	sort.Slice(others, func(i, j int) bool { return others[i].started.After(others[j].started) })
	for i, t := range others {
		if i >= 20 {
			delete(r.tasks, t.ID)
		}
	}
}

func without(ports []int, p int) []int {
	var out []int
	for _, x := range ports {
		if x != p {
			out = append(out, x)
		}
	}
	return out
}

func (r *Runner) direction(ctx context.Context, t *Task, c Checked, addr netip.Addr, ports []int, reverse bool, index int) (Result, error) {
	dir := "upload"
	if reverse {
		dir = "download"
	}
	connect := r.Connect
	if connect <= 0 {
		connect = DefaultConnectTimeout
	}
	path := r.Path
	if path == "" {
		path = "iperf3"
	}
	run := r.Exec
	if run == nil {
		run = ExecCommand
	}
	var attempts []string
	for i, port := range ports {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		r.update(t, func(t *Task) {
			t.State, t.Phase, t.Direction, t.DirectionIndex = StateRunning, dir, dir, index+1
			t.CurrentPort, t.Attempt = port, i+1
			t.Percent = float64(int((float64(index)+float64(i)/float64(len(ports)))/float64(t.DirectionTotal)*1000)) / 10
			t.phaseAt = r.now()
		})
		args := []string{"-c", addr.String(), "-p", strconv.Itoa(port), "--connect-timeout", strconv.Itoa(int(connect / time.Millisecond)),
			"-t", strconv.Itoa(c.Duration), "-P", strconv.Itoa(c.Parallel), "-J"}
		if reverse {
			args = append(args, "-R")
		}
		actx, cancel := context.WithTimeout(ctx, time.Duration(c.Duration+5)*time.Second)
		stdout, stderr, err := run(actx, path, args)
		timedOut := actx.Err() != nil
		cancel()
		if err != nil && (errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)) {
			return Result{}, fail(ErrUnavailable, "")
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if err == nil {
			res, perr := Parse(stdout)
			if perr == nil {
				res.Port = port
				return res, nil
			}
			attempts = append(attempts, fmt.Sprintf("%d: %s", port, perr.Error()))
		} else if timedOut {
			attempts = append(attempts, fmt.Sprintf("%d: timeout", port))
		} else {
			raw := stderr
			if len(raw) == 0 {
				raw = stdout
			}
			if _, perr := Parse(raw); perr != nil {
				attempts = append(attempts, fmt.Sprintf("%d: %s", port, perr.Error()))
			} else {
				attempts = append(attempts, fmt.Sprintf("%d: %s", port, summary(string(raw))))
			}
		}
		r.update(t, func(t *Task) {
			if len(attempts) > 4 {
				t.Attempts = append([]string(nil), attempts[len(attempts)-4:]...)
			} else {
				t.Attempts = append([]string(nil), attempts...)
			}
		})
	}
	return Result{}, fail(ErrAllPorts, "")
}

// snapshot copies t with its live elapsed time (caller holds r.mu).
func (r *Runner) snapshot(t *Task) Task {
	c := *t
	c.Results = append([]Result(nil), t.Results...)
	c.Attempts = append([]string(nil), t.Attempts...)
	if c.FinishedAt == "" {
		now := r.now()
		c.ElapsedSeconds = float64(now.Sub(t.started).Milliseconds()) / 1000
		// Live progress inside an attempt: time within the run.
		if t.State == StateRunning && t.Duration > 0 && t.DirectionTotal > 0 && !t.phaseAt.IsZero() {
			frac := now.Sub(t.phaseAt).Seconds() / float64(t.Duration)
			if frac > 0.99 {
				frac = 0.99
			}
			base := float64(t.DirectionIndex - 1)
			p := (base + frac) / float64(t.DirectionTotal) * 100
			if p > c.Percent {
				c.Percent = float64(int(p*10)) / 10
			}
		}
	}
	return c
}

// Status returns a task of ws (the active one when id is empty).
func (r *Runner) Status(ws, id string) (Task, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == "" {
		if r.active != nil && r.active.Workspace == ws {
			return r.snapshot(r.active), true
		}
		if h := r.history[ws]; len(h) > 0 {
			return r.snapshot(h[0]), true
		}
		return Task{}, false
	}
	t, ok := r.tasks[id]
	if !ok || t.Workspace != ws {
		return Task{}, false // another Workspace's task does not exist here
	}
	return r.snapshot(t), true
}

// Busy reports whether a test runs (in any Workspace) and whether it is
// one of ws.
func (r *Runner) Busy(ws string) (busy, own bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active != nil, r.active != nil && r.active.Workspace == ws
}

// History returns ws's recent finished tests (newest first).
func (r *Runner) History(ws string) []Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Task{}
	for _, t := range r.history[ws] {
		out = append(out, r.snapshot(t))
	}
	return out
}

// Stop cancels ws's running task id.
func (r *Runner) Stop(ctx context.Context, ws, actor, id string) (Task, error) {
	r.mu.Lock()
	t, ok := r.tasks[id]
	if !ok || t.Workspace != ws {
		r.mu.Unlock()
		return Task{}, fail(ErrNotFound, "")
	}
	if r.active != t {
		snap := r.snapshot(t)
		r.mu.Unlock()
		return snap, nil // already finished
	}
	cancel, done := r.cancel, r.done
	t.Phase = "stopping"
	r.mu.Unlock()
	r.audit(ctx, actor, ws, "diagnostics.iperf.stop", id, "success", nil)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshot(t), nil
}

// Wait blocks until no test runs (tests and shutdown).
func (r *Runner) Wait() {
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Shutdown stops a running test.
func (r *Runner) Shutdown() {
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.Wait()
}
