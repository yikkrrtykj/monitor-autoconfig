package infra

import (
	"context"
	"sync"
	"time"
)

// epoch0 is before every test window.
var epoch0 = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// seg is an open attribution segment from epoch0.
func seg(dev, port string, idx int) Seg {
	return Seg{From: epoch0, DeviceID: dev, PortID: port, IfIndex: idx, Epoch: "b1"}
}

// bindings returns active bindings with no subject bound.
func bindings() Bindings {
	return Bindings{Active: true, By: map[string]Binding{}, Holders: map[string][]string{}}
}

// with binds key to segs (state bound).
func (b Bindings) with(key string, segs ...Seg) Bindings {
	b.By[key] = finish(Binding{State: BindingBound, Segments: segs}, Subject{Key: key})
	return b
}

// state sets key to an unbound state.
func (b Bindings) state(key, state string) Bindings {
	b.By[key] = finish(Binding{State: state}, Subject{Key: key})
	return b
}

// autoAttributor binds every subject to an open segment of a device named
// after its address (dev:<address>, port:<key>), except the keys listed in
// states (bound to that state instead). Holders are the extra holders of
// target addresses.
type autoAttributor struct {
	states  map[string]string
	holders map[string][]string
	ifIndex map[string]int // port-name subjects: the ifIndex their port maps
	ws      string
	calls   int
	hook    func(n int)
	mu      sync.Mutex
}

func (a *autoAttributor) Resolve(_ context.Context, ws string, subjects []Subject, addresses []string, from, to time.Time) (Bindings, error) {
	a.mu.Lock()
	a.calls++
	n, hook := a.calls, a.hook
	a.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	b := bindings()
	for _, s := range subjects {
		if st, ok := a.states[s.Key]; ok {
			b = b.state(s.Key, st)
			continue
		}
		idx := s.IfIndex
		if len(s.PortNames) > 0 {
			idx = a.ifIndex[s.Key]
		}
		b = b.with(s.Key, Seg{From: epoch0, DeviceID: "dev:" + s.Address, PortID: "port:" + s.Key, IfIndex: idx, Epoch: "b1"})
	}
	for _, addr := range addresses {
		b.Holders[addr] = append([]string{ws}, a.holders[addr]...)
	}
	return b, nil
}
