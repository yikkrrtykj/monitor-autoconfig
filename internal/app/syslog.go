package app

import (
	"context"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"net/netip"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/syslog"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// syslogRuntime receives switch logs (V2.1, Refs #231): the tracker turns
// them into network-event signals, the store keeps them for the log page.
// The receiver exists only when a listen address is configured and the
// collection plan can name the device a datagram came from.
type syslogRuntime struct {
	Tracker  *syslog.Tracker
	Store    *syslog.Store
	Receiver *syslog.Receiver
	addr     string
	// readPorts reads one device's ifName -> ifOperStatus (nil without
	// collection): it confirms the recovery of port-shutting events.
	readPorts func(ctx context.Context, ws string, addr netip.Addr) (map[string]int, error)
	// portCursor is where the next port-check round starts (used only by
	// the port-check goroutine).
	portCursor int
}

const (
	// portCheckEvery: how often open port-shutting events are confirmed.
	portCheckEvery = 30 * time.Second
	// portCheckTimeout bounds one device read; portCheckMaxHosts bounds one
	// round so a storm of events on many switches cannot pile up reads.
	portCheckTimeout  = 10 * time.Second
	portCheckMaxHosts = 16
)

func (a *App) newSyslog() {
	rt := &syslogRuntime{Tracker: syslog.NewTracker(),
		Store: syslog.NewStore(a.Store, a.Config.SyslogRetention.D(), a.Config.SyslogMaxRows)}
	if addr := a.Config.SyslogAddress(); addr != "" && a.Collection != nil {
		rt.addr = addr
		rt.Receiver = &syslog.Receiver{Resolve: a.Collection.SourceWorkspace, Handle: rt.handle}
	}
	if a.Collection != nil {
		rt.readPorts = a.Collection.PortStates
		// A flap seen in a switch's forwarding table alerts under the same
		// key as its MACFLAP log, so a lost log does not hide a loop.
		a.Collection.SetMACFlapSink(func(ws, host string, f collect.MACFlap, at time.Time) {
			rt.Tracker.ObserveTableFlap(ws, host, f.MAC, f.VLAN, f.PortA, f.PortB, f.Moves, f.Window, f.Quiet, at)
		})
	}
	a.Syslog = rt
}

func (rt *syslogRuntime) handle(ws string, src netip.Addr, f syslog.Frame, at time.Time) {
	host := src.String()
	rt.Tracker.Observe(ws, host, f.Text, at)
	rt.Store.Enqueue(ws, host, f, at)
}

// run listens (a bind failure is logged and leaves logs off, never the
// server), writes the store and advances the tracker's timers.
func (a *App) runSyslog(ctx context.Context) {
	rt := a.Syslog
	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.Store.Run(ctx, func(err error) { a.Logger.Warn("syslog store write failed", "error", err.Error()) })
	}()
	if rt.Receiver != nil {
		if err := rt.Receiver.Listen(rt.addr); err != nil {
			a.Logger.Warn("syslog listen failed; switch log alerts are off", "address", rt.addr, "error", err.Error())
		} else {
			a.Logger.Info("syslog listening", "address", rt.addr)
			go rt.Receiver.Run(ctx)
		}
	}
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		if rt.readPorts == nil {
			return
		}
		t := time.NewTicker(portCheckEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				rt.checkPorts(ctx, time.Now, func(ws, host string, err error) {
					a.Logger.Debug("syslog port check failed", "workspace", ws, "address", host, "error", err.Error())
				})
			}
		}
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			<-done
			<-checked
			return
		case now := <-tick.C:
			rt.Tracker.Tick(now)
		}
	}
}

// checkPorts reads, one device at a time, the ports of open port-shutting
// events and feeds the tracker: an up port confirms the recovery that a
// lost "up" log would have. A failed read changes nothing. A round reads
// at most portCheckMaxHosts devices and the next round goes on after the
// last one read, so every device is visited even when there are more.
func (rt *syslogRuntime) checkPorts(ctx context.Context, now func() time.Time, failed func(ws, host string, err error)) {
	type dev struct{ ws, host string }
	var devs []dev
	for _, ws := range rt.Tracker.PortCheckWorkspaces() {
		seen := map[string]bool{}
		for _, c := range rt.Tracker.PortChecks(ws) {
			if !seen[c.Host] {
				seen[c.Host] = true
				devs = append(devs, dev{ws, c.Host})
			}
		}
	}
	if len(devs) == 0 {
		rt.portCursor = 0
		return
	}
	n := min(len(devs), portCheckMaxHosts)
	first := rt.portCursor % len(devs)
	rt.portCursor = (first + n) % len(devs)
	for i := 0; i < n && ctx.Err() == nil; i++ {
		d := devs[(first+i)%len(devs)]
		addr, err := netip.ParseAddr(d.host)
		if err != nil {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, portCheckTimeout)
		states, err := rt.readPorts(rctx, d.ws, addr)
		cancel()
		if err != nil {
			if failed != nil {
				failed(d.ws, d.host, err)
			}
			continue
		}
		rt.Tracker.ObservePortStates(d.ws, d.host, states, now())
	}
}

// configure applies the Workspace's network-event rules to the tracker.
func (rt *syslogRuntime) configure(ws string, f wsconfig.Notification) {
	if rt == nil {
		return
	}
	rt.Tracker.Configure(ws, syslog.Config{Kinds: f.EventKinds(), GatewayMACs: f.GatewayMACs,
		UplinkPorts: f.GatewayUplinkPorts, FlapWindow: time.Duration(f.MACFlapWindowSeconds) * time.Second,
		FlapThreshold: f.MACFlapThreshold})
}

// signals names each switch by the Ping view when it has the address.
func (a *App) syslogSignals(ws string, now time.Time) []notify.Signal {
	if a.Syslog == nil {
		return nil
	}
	names := map[string]string{}
	if a.Ping != nil {
		if v, ok := a.Ping.Get(ws); ok {
			for _, r := range v.Targets {
				if r.Address != "" && r.Name != "" {
					names[r.Address] = r.Name
				}
			}
		}
	}
	return a.Syslog.Tracker.Signals(ws, now, func(addr string) string { return names[addr] })
}

// List serves the log page.
func (rt *syslogRuntime) List(ctx context.Context, ws string, q syslog.Query) ([]syslog.Row, error) {
	return rt.Store.List(ctx, ws, q)
}

// Status reports intake health; Listening stays empty when no port is
// configured (shadow mode or syslog_listen "off").
func (rt *syslogRuntime) Status() syslog.Status {
	st := syslog.Status{Store: rt.Store.Stats(), TrackerDropped: rt.Tracker.Dropped()}
	if rt.Receiver != nil {
		st.Receiver = rt.Receiver.Stats()
	}
	return st
}
