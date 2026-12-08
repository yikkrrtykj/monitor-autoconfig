// Package notify evaluates alert signals per Workspace and delivers
// notifications to Feishu (V2.0-E E3).
//
// Contract (V1 parity, alertmanager-feishu-bridge + feishu_bridge):
//   - an alert fires only after the problem persisted for the sustain
//     period; one notification per firing episode (deduplicated by key);
//   - a recovery is notified only after OK persisted for the recover
//     period; unknown / stale signals never count towards a recovery and
//     never start a firing;
//   - categories are isolated: player Ping, infrastructure, AP ICMP and
//     the AP controller are separate keys from separate sources;
//   - shadow mode never sends anything (deliveries are recorded only).
package notify

import (
	"sort"
	"time"
)

// Categories. Each comes from its own source and never stands for another.
const (
	CategoryInfra        = "infra"
	CategoryPlayerPing   = "player_ping"
	CategoryAPICMP       = "ap_icmp"
	CategoryAPController = "ap_controller"
)

// Categories lists every category in display order.
var Categories = []string{CategoryInfra, CategoryPlayerPing, CategoryAPICMP, CategoryAPController}

// Status of one signal at evaluation time.
type Status string

const (
	StatusOK      Status = "ok"
	StatusProblem Status = "problem"
	// StatusUnknown: no trusted current value (stale, expired, source
	// error, not attributed). Never a recovery, never a firing.
	StatusUnknown Status = "unknown"
)

// Signal is one evaluated fact of one alert key.
type Signal struct {
	Key      string
	Category string
	Subject  string
	Status   Status
	// Detail is shown in the notification (bounded by the caller).
	Detail map[string]string
}

// Phases of a stored alert state (normal keys are not stored).
const (
	PhasePending    = "pending"
	PhaseFiring     = "firing"
	PhaseRecovering = "recovering"
)

// State is the stored evaluation state of one key.
type State struct {
	Key          string
	Category     string
	Subject      string
	Phase        string
	ProblemSince time.Time
	OKSince      *time.Time
	// UnknownSince is set while a firing key has no trusted value (or is
	// missing from the signals); it is cleared by any trusted value.
	UnknownSince *time.Time
	EventID      string
	Detail       map[string]string
}

// Rules are the evaluation parameters of one Workspace.
type Rules struct {
	Sustain time.Duration
	Recover time.Duration
	// Withdraw closes a firing key that stayed unknown or missing this
	// long, without a recovery notification (resolution "withdrawn").
	Withdraw time.Duration
	// Enabled categories; signals of other categories are ignored (a
	// disabled category's open alerts are withdrawn).
	Enabled map[string]bool
}

// Defaults (V1: 60 s sustained offline before a card, recovery after the
// probe is healthy again; V2 also requires a sustained recovery).
const (
	DefaultSustain  = 60 * time.Second
	DefaultRecover  = 60 * time.Second
	DefaultWithdraw = time.Hour
)

// Transition kinds.
const (
	TransitionFiring    = "firing"
	TransitionResolved  = "resolved"
	TransitionWithdrawn = "withdrawn"
)

// Transition is a change that must be persisted with its event (and, for
// firing / resolved, notified exactly once).
type Transition struct {
	Kind  string
	State State
	At    time.Time
}

// Step advances the states with the signals of one evaluation. prev is not
// modified. Signals with an empty key or an unknown category are ignored.
func Step(prev map[string]State, sigs []Signal, rules Rules, now time.Time) (map[string]State, []Transition) {
	next := make(map[string]State, len(prev))
	for k, s := range prev {
		next[k] = s
	}
	var out []Transition
	seen := map[string]bool{}
	for _, sig := range sigs {
		if sig.Key == "" || !validCategory(sig.Category) || seen[sig.Key] {
			continue
		}
		if !rules.Enabled[sig.Category] {
			continue
		}
		seen[sig.Key] = true
		st, has := next[sig.Key]
		if has && st.Category != sig.Category {
			// A key never changes category; treat as a different alert.
			continue
		}
		if !has {
			if sig.Status != StatusProblem {
				continue
			}
			st = State{Key: sig.Key, Category: sig.Category, Subject: sig.Subject, Phase: PhasePending, ProblemSince: now, Detail: sig.Detail}
		}
		if sig.Subject != "" {
			st.Subject = sig.Subject
		}
		switch st.Phase {
		case PhasePending:
			switch sig.Status {
			case StatusProblem:
				st.Detail = sig.Detail
				if now.Sub(st.ProblemSince) >= rules.Sustain {
					st.Phase = PhaseFiring
					st.UnknownSince = nil
					next[sig.Key] = st
					out = append(out, Transition{Kind: TransitionFiring, State: st, At: now})
					continue
				}
				next[sig.Key] = st
			default:
				// OK ends a pending problem; unknown does not prove the
				// problem continued, so it never completes a sustain.
				delete(next, sig.Key)
			}
		case PhaseFiring, PhaseRecovering:
			switch sig.Status {
			case StatusProblem:
				st.Phase, st.OKSince, st.UnknownSince = PhaseFiring, nil, nil
				st.Detail = sig.Detail
				next[sig.Key] = st
			case StatusOK:
				st.UnknownSince = nil
				if st.Phase == PhaseFiring || st.OKSince == nil {
					t := now
					st.Phase, st.OKSince = PhaseRecovering, &t
				}
				if now.Sub(*st.OKSince) >= rules.Recover {
					delete(next, sig.Key)
					out = append(out, Transition{Kind: TransitionResolved, State: st, At: now})
					continue
				}
				next[sig.Key] = st
			default:
				// Unknown / stale: the recovery clock restarts; the alert
				// stays open.
				st = unknownTick(st, now)
				if now.Sub(*st.UnknownSince) >= rules.Withdraw {
					delete(next, sig.Key)
					out = append(out, Transition{Kind: TransitionWithdrawn, State: st, At: now})
					continue
				}
				next[sig.Key] = st
			}
		}
	}
	// Keys without a signal (removed target, disabled category): pending
	// ones are dropped; open ones count as unknown until withdrawn.
	keys := make([]string, 0, len(next))
	for k := range next {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		st := next[k]
		if st.Phase == PhasePending {
			delete(next, k)
			continue
		}
		st = unknownTick(st, now)
		if !rules.Enabled[st.Category] || now.Sub(*st.UnknownSince) >= rules.Withdraw {
			delete(next, k)
			out = append(out, Transition{Kind: TransitionWithdrawn, State: st, At: now})
			continue
		}
		next[k] = st
	}
	return next, out
}

func unknownTick(st State, now time.Time) State {
	if st.Phase == PhaseRecovering {
		st.Phase = PhaseFiring
	}
	st.OKSince = nil
	if st.UnknownSince == nil {
		t := now
		st.UnknownSince = &t
	}
	return st
}

func validCategory(c string) bool {
	for _, x := range Categories {
		if x == c {
			return true
		}
	}
	return false
}
