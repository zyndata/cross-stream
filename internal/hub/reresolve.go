package hub

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
	"github.com/zyndata/cross-stream/internal/hub/netcfg"
	"github.com/zyndata/cross-stream/internal/wire"
)

// A UDP path resolves its server endpoint only when it dials, and its
// socket never fails by itself: after the server's address changes (DDNS)
// every path keeps sending to the old one, and with two or more paths
// endpointFallback moves none of them (all dead = the server). So while no
// path works the endpoint names are looked up again, after reresolveAfter
// and then at a gap doubling up to reresolveMax; when they no longer give
// the addresses of the last time a path worked, every path redials. When
// the hub cannot look them up (no link of its own: its DNS goes through the
// tunnel), the relays redial instead at the same times and look the names
// up on the phone; local paths use the hub's resolver, so a redial would
// not help them.
const (
	reresolveAfter = 30 * time.Second
	reresolveMax   = 5 * time.Minute
	reresolveWait  = 5 * time.Second // one round of lookups
)

// lookupKind is what a lookup of the endpoint names is for.
type lookupKind int

const (
	lookupNone  lookupKind = iota
	lookupKnown            // a path works: remember the addresses
	lookupCheck            // no path works: compare with the remembered ones
)

// epResolver plans the lookups (tickLoop) and judges their answers (lookup
// goroutine).
type epResolver struct {
	mu        sync.Mutex
	working   bool          // a path worked at the last tick
	noneSince time.Time     // no path has worked since (zero = unknown or one works)
	next      time.Time     // next check while none works
	gap       time.Duration // gap after it
	busy      bool          // a lookup runs
	known     []netip.Addr  // addresses of the last time a path worked (sorted; nil = not known)
	wg        sync.WaitGroup
}

// tick reports the lookup to start now, given whether any path works.
func (r *epResolver) tick(now time.Time, working bool) lookupKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	if working {
		was := r.working
		r.working, r.noneSince = true, time.Time{}
		if was || r.busy {
			return lookupNone
		}
		r.busy = true
		return lookupKnown
	}
	if r.working || r.noneSince.IsZero() {
		r.working, r.noneSince = false, now
		r.next, r.gap = now.Add(reresolveAfter), reresolveAfter
		return lookupNone
	}
	if r.busy || now.Before(r.next) {
		return lookupNone
	}
	r.next, r.gap = now.Add(r.gap), min(2*r.gap, reresolveMax)
	r.busy = true
	return lookupCheck
}

// rrAction is what the answer of a lookup asks for.
type rrAction int

const (
	rrNone   rrAction = iota
	rrRedial          // the names give other addresses: every path redials
	rrRelays          // the hub could not look them up: the relays redial
)

// result takes a lookup's sorted addresses (nil = it failed) and reports
// what the paths should do.
func (r *epResolver) result(kind lookupKind, addrs []netip.Addr) rrAction {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.busy = false
	switch {
	case len(addrs) == 0 && kind == lookupCheck && !r.working:
		return rrRelays
	case len(addrs) == 0:
		return rrNone
	case kind == lookupKnown || r.working || r.known == nil:
		r.known = addrs
		return rrNone
	case !slices.Equal(addrs, r.known):
		return rrRedial
	}
	return rrNone
}

// reresolve runs once a second from tickLoop (see epResolver). A redial
// sends relays their endpoint again (a relay redials on every endpoint
// message and looks the name up on the phone) and makes local paths dial
// again; the nft loop guard gets the new addresses too.
func (d *Daemon) reresolve(ctx context.Context, now time.Time, st bond.Stats) {
	if len(st.Paths) == 0 {
		return
	}
	working := false
	for _, p := range st.Paths {
		switch {
		case p.State == bond.Alive.String(), p.State == bond.Suspect.String(), p.State == bond.Sleeping.String():
			working = true
		case p.State == bond.Dead.String() && p.PongStreak > 0: // the server answers it
			working = true
		}
	}
	d.mu.Lock()
	var eps []string
	if d.enr != nil && !d.enrolling {
		eps = orderedEndpoints(d.enr.Endpoints)
	}
	d.mu.Unlock()
	hosts := endpointNames(eps)
	if len(hosts) == 0 { // IP addresses only: nothing can change
		return
	}
	kind := d.rr.tick(now, working)
	if kind == lookupNone {
		return
	}
	d.rr.wg.Add(1)
	go func() {
		defer d.rr.wg.Done()
		addrs := d.lookupNames(ctx, hosts)
		act := d.rr.result(kind, addrs)
		if ctx.Err() != nil {
			return
		}
		switch act {
		case rrRedial:
			d.log.Info("server endpoint address changed, paths redial", "addrs", addrs)
			d.redialRelays()
			d.redialLocal()
			d.refreshLoopGuard(ctx, eps)
		case rrRelays:
			d.log.Info("server endpoint names not resolved on the hub, relays redial")
			d.redialRelays()
		}
	}()
}

// endpointNames returns the host names of eps (IP addresses left out).
func endpointNames(eps []string) []string {
	var out []string
	for _, s := range eps {
		e, err := wire.ParseEndpoint(s)
		if err != nil || slices.Contains(out, e.Host) {
			continue
		}
		if _, err := netip.ParseAddr(e.Host); err == nil {
			continue
		}
		out = append(out, e.Host)
	}
	return out
}

// lookupNames resolves hosts to IPv4 addresses as transport.Dialer does
// (sorted, no duplicates); nil when any lookup fails.
func (d *Daemon) lookupNames(ctx context.Context, hosts []string) []netip.Addr {
	lookup := d.cfg.LookupIP
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	ctx, cancel := context.WithTimeout(ctx, reresolveWait)
	defer cancel()
	var out []netip.Addr
	for _, h := range hosts {
		ips, err := lookup(ctx, "ip4", h)
		if err != nil || len(ips) == 0 {
			d.log.Debug("server endpoint lookup", "host", h, "err", err)
			return nil
		}
		for _, ip := range ips {
			out = append(out, ip.Unmap())
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

// redialRelays sends every connected relay its endpoint again: it redials
// and looks the name up on the phone.
func (d *Daemon) redialRelays() {
	d.mu.Lock()
	rcs := d.connected()
	d.mu.Unlock()
	for _, rc := range rcs {
		d.sendEndpoint(rc)
	}
}

// redialLocal makes every local path dial its server endpoint again.
func (d *Daemon) redialLocal() {
	d.mu.Lock()
	lps := d.localPaths()
	d.mu.Unlock()
	for _, lp := range lps {
		lp.redial()
	}
}

// refreshLoopGuard puts the server endpoints' current addresses into the
// nft loop guard (NetSetup, Linux).
func (d *Daemon) refreshLoopGuard(ctx context.Context, eps []string) {
	if !d.cfg.NetSetup || !netcfg.LoopGuard {
		return
	}
	ips := serverIPs(ctx, eps)
	if len(ips) == 0 {
		return
	}
	if err := d.applyLAN(ctx, func(l *netcfg.LAN) bool {
		if slices.Equal(l.Blocked, ips) {
			return false
		}
		l.Blocked = ips
		return true
	}); err != nil {
		d.log.Warn("nft rules", "err", err)
	}
}
