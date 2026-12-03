package hub

import (
	"slices"
	"sync/atomic"
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
	"github.com/zyndata/cross-stream/internal/session"
	"github.com/zyndata/cross-stream/internal/transport"
)

// PathConn is one hub path to the server (architecture.md "Local uplinks on
// the hub"): relayPath through a relay phone, localPath through one of the
// hub's own interfaces.
type PathConn interface {
	session.Sender
	PathID() uint8
	// Stream reports a TCP/WSS path (no fast retransmit, ETA penalty).
	Stream() bool
}

// fallbackPath is a path whose server endpoint moves on when it stays dead
// (endpointFallback).
type fallbackPath interface {
	PathConn
	fallbackKey() string // key of Daemon.lastEP
	track() *epTrack     // guarded by Daemon.mu
	endpointMoved()      // called without Daemon.mu after the endpoint changed
}

// epTrack is a path's server endpoint (ep and deadSince guarded by
// Daemon.mu).
type epTrack struct {
	ep        string
	deadSince time.Time    // path not working since (endpoint fallback)
	holdStart time.Time    // first tick of this dead time with a PONG streak (zero = none yet)
	workedAt  time.Time    // last tick the path worked (or was first seen)
	stream    atomic.Bool  // ep is a TCP/WSS endpoint
	conns     atomic.Int32 // TCP connections for a tcp:// ep (connPolicy)
	policy    *connPolicy  // owned by the path's stats loop (relayLoop / uplinkTick)

	// UDP retry after a fallback (step): retryAt is when the next try is
	// due (zero = not planned), retryGap the gap after a fallback move or a
	// failed try (0 = udpRetryFirst), retryFrom the endpoint that worked
	// before a try runs ("" = none), retryStart when it began, triedAt the
	// start of the confirmed try the path is on UDP from (zero = none, or
	// UDP held udpRetryFirst since).
	retryAt    time.Time
	retryGap   time.Duration
	retryFrom  string
	retryStart time.Time
	triedAt    time.Time
}

// A path that fell back to TCP/WSS tries the first (UDP) endpoint again
// after udpRetryFirst of working, doubling up to udpRetryMax after each
// failed try (2026-11-26: the S23 fell back to TCP in the evening and never
// went back; a commercial client rotates its transport every 10 min). A try
// counts as working after udpRetryConfirm on UDP; its backoff clears only
// after udpRetryFirst on UDP, and UDP that fails before counts as a failed
// try (a carrier that cuts long UDP flows). After a fallback move while
// another path carried the traffic the first try comes after
// udpRetryAfterMove: a link without any connectivity looks the same as a
// carrier that blocks UDP when it is moved (2026-12-02: the S23 on the
// home Wi-Fi landed on TCP and stayed there 12.5 min).
const (
	udpRetryFirst     = 10 * time.Minute
	udpRetryAfterMove = 30 * time.Second
	udpRetryMax       = 2 * time.Hour
	udpRetryConfirm   = 15 * time.Second
)

// recoverMargin is added to a recovering path's PONGs at the DEAD probe
// rate (recoverHold): the RTT and the 1-s tick.
const recoverMargin = 2 * time.Second

// recoverHold is how long a DEAD path collecting PONGs keeps its endpoint:
// the PONGs it needs (anti-flap: up to bond.MaxPongsToAlive) at the DEAD
// probe rate, plus recoverMargin.
func recoverHold(pongsNeeded int) time.Duration {
	return time.Duration(max(pongsNeeded, bond.PongsToAlive))*bond.DeadProbeInterval + recoverMargin
}

// epTick is what endpointFallback knows about a path at one tick.
type epTick struct {
	working    bool          // ALIVE, SUSPECT or SLEEPING
	recovering bool          // DEAD with a PONG streak: on its way back to ALIVE
	holdFor    time.Duration // how long a recovering path keeps its endpoint (recoverHold)
	otherWorks bool          // another path works: a failed UDP try cannot take the hub offline
	alone      bool          // no other path worked in the last udpRetryFirst: it tries UDP too, at the long gap
	wait       time.Duration // time dead before a move
}

// step is endpointFallback for one path. A recovering path keeps its
// endpoint, its dead time starting again, for holdFor from the first tick
// it had PONGs in this dead time; after that its dead time runs on (a path
// whose PONGs come but never bring it back, or a failed UDP try that gets
// PONGs, still moves). A due UDP try waits, with its time kept, until
// another path works or no other path has worked for udpRetryFirst
// (alone). It reports whether t.ep changed.
func (t *epTrack) step(now time.Time, eps []string, in epTick) bool {
	if in.working {
		t.deadSince, t.holdStart = time.Time{}, time.Time{}
		return t.tryUDP(now, eps, in)
	}
	if in.recovering { // the server answers on this endpoint: let it come back
		if t.holdStart.IsZero() {
			t.holdStart = now
		}
		if now.Sub(t.holdStart) < in.holdFor {
			t.deadSince = now
			return false
		}
	}
	if t.deadSince.IsZero() {
		t.deadSince = now
		return false
	}
	if len(eps) < 2 || now.Sub(t.deadSince) < in.wait {
		return false
	}
	t.deadSince, t.holdStart = now, time.Time{}
	if t.retryFrom != "" { // UDP still fails: back to what worked, try later
		t.setEP(t.retryFrom)
		t.retryFrom = ""
		t.retryGap = min(2*t.nextGap(), udpRetryMax)
		t.retryAt = now.Add(t.retryGap)
		return true
	}
	i := slices.Index(eps, t.ep)
	t.setEP(eps[(i+1)%len(eps)])
	t.retryAt = time.Time{} // counted from when the path works on the new endpoint
	switch {
	case i == 0 && !t.triedAt.IsZero(): // UDP failed soon after a try: as a failed try
		t.retryGap = min(2*t.nextGap(), udpRetryMax)
	case t.retryGap == 0 && !in.alone:
		t.retryGap = udpRetryAfterMove
	}
	t.triedAt = time.Time{}
	return true
}

// tryUDP is step for a working path: it plans and starts the UDP try of a
// path on a fallback endpoint and judges a running one. It reports whether
// t.ep changed.
func (t *epTrack) tryUDP(now time.Time, eps []string, in epTick) bool {
	if t.retryFrom != "" {
		if now.Sub(t.retryStart) >= udpRetryConfirm { // UDP works again; its backoff stays for now
			t.retryFrom, t.retryAt, t.triedAt = "", time.Time{}, t.retryStart
		}
		return false
	}
	if len(eps) < 2 || t.ep == eps[0] { // on UDP: it passes on this link
		t.retryAt = time.Time{}
		if t.triedAt.IsZero() || now.Sub(t.triedAt) >= udpRetryFirst {
			t.retryGap, t.triedAt = 0, time.Time{}
		}
		return false
	}
	if t.retryAt.IsZero() {
		t.retryAt = now.Add(t.nextGap())
	}
	if now.Before(t.retryAt) || (!in.otherWorks && !in.alone) {
		return false
	}
	t.retryFrom, t.retryStart, t.retryAt = t.ep, now, time.Time{}
	t.setEP(eps[0])
	return true
}

// nextGap is the time on a fallback endpoint before the next UDP try.
func (t *epTrack) nextGap() time.Duration {
	if t.retryGap == 0 {
		return udpRetryFirst
	}
	return t.retryGap
}

// initConns sets up the path's connection policy (fixed > 0: override).
func (t *epTrack) initConns(fixed int) {
	t.policy = newConnPolicy(fixed)
	t.conns.Store(int32(t.policy.conns()))
}

// tcpConns is the number of TCP connections a tcp:// endpoint gets.
func (t *epTrack) tcpConns() int { return max(int(t.conns.Load()), 1) }

// observeConns feeds a connection set's counters to the policy; it returns
// the new number when it changed.
func (t *epTrack) observeConns(now time.Time, c transport.TCPCounters) (int, bool) {
	if t.policy == nil || c.Conns == 0 {
		return 0, false
	}
	n, changed := t.policy.update(now, c.Retrans, c.Sent)
	if changed {
		t.conns.Store(int32(n))
	}
	return n, changed
}

// setEP records the endpoint (with Daemon.mu held).
func (t *epTrack) setEP(ep string) {
	t.ep = ep
	t.stream.Store(transportOf(ep) == "tcp" || transportOf(ep) == "wss")
}

// Stream reports whether the path reaches the server over TCP/WSS.
func (t *epTrack) Stream() bool { return t.stream.Load() }

// fallbackPaths lists the connected relays and running local paths. Caller
// holds mu.
func (d *Daemon) fallbackPaths() []fallbackPath {
	var out []fallbackPath
	for _, rc := range d.connected() {
		out = append(out, rc)
	}
	for _, lp := range d.localPaths() {
		out = append(out, lp)
	}
	return out
}

// endpointFallback moves a path whose path stays DEAD to the next server
// endpoint (UDP → TCP → WSS → UDP …; protocol.md §3) after
// EndpointFallbackAfter while another path is ALIVE. With no ALIVE path
// only a single path moves (after 3 × the time: several paths dead at once
// means the server is down, and moving them all to TCP/WSS would only slow
// the return). A DEAD path that is collecting PONGs (on its way back to
// ALIVE) keeps its endpoint for a while (recoverHold). A path that works
// keeps its endpoint for its next start; one that works on a fallback
// endpoint tries UDP again now and then (step), while another path works
// (ALIVE, SUSPECT or a SLEEPING backup) or when no other path has worked
// for udpRetryFirst (the hub's only path, or the others stay DEAD).
func (d *Daemon) endpointFallback(now time.Time, st bond.Stats) {
	working := make(map[uint8]bool, len(st.Paths))
	recovering := make(map[uint8]bool, len(st.Paths))
	pongsNeeded := make(map[uint8]int, len(st.Paths))
	anyAlive := false
	for _, p := range st.Paths {
		switch p.State {
		case bond.Alive.String(), bond.Suspect.String(), bond.Sleeping.String():
			working[p.ID] = true
		}
		recovering[p.ID] = p.State == bond.Dead.String() && p.PongStreak > 0
		pongsNeeded[p.ID] = p.PongsNeeded
		anyAlive = anyAlive || p.State == bond.Alive.String()
	}
	d.mu.Lock()
	if d.enrolling { // d.enr is the old server's: no move while the new one is asked
		d.mu.Unlock()
		return
	}
	var eps []string
	if d.enr != nil {
		eps = orderedEndpoints(d.enr.Endpoints)
	}
	var moves []fallbackPath
	ps := d.fallbackPaths()
	for _, p := range ps { // a path seen for the first time counts as working
		if t := p.track(); working[p.PathID()] || t.workedAt.IsZero() {
			t.workedAt = now
		}
	}
	for _, p := range ps {
		t := p.track()
		id := p.PathID()
		// A failed UDP try goes back after EndpointFallbackAfter even with no
		// ALIVE path: the endpoint it came from worked a moment ago.
		retrying := t.retryFrom != ""
		if !working[id] && !anyAlive && len(ps) > 1 && !retrying { // the server, not this carrier: no dead time counted
			t.deadSince, t.holdStart = time.Time{}, time.Time{}
			continue
		}
		in := epTick{working: working[id], recovering: recovering[id], holdFor: recoverHold(pongsNeeded[id]),
			alone: alone(now, ps, id), wait: EndpointFallbackAfter}
		for pid, w := range working {
			in.otherWorks = in.otherWorks || (w && pid != id)
		}
		if !anyAlive && !retrying {
			in.wait *= 3
		}
		if t.step(now, eps, in) {
			switch {
			case !retrying && t.retryFrom == "": // a fallback move, not a UDP try or its end
				delete(d.lastEP, p.fallbackKey())
			case !retrying: // a try starts: no longer a working path for the rest of this tick
				working[id] = false
			}
			moves = append(moves, p)
			continue
		}
		if working[id] && t.retryFrom == "" {
			d.lastEP[p.fallbackKey()] = t.ep
		}
	}
	d.mu.Unlock()
	for _, p := range moves {
		p.endpointMoved()
	}
}

// alone reports whether no path of ps but id worked in the last
// udpRetryFirst: the hub's only path, or one next to paths that stay DEAD
// (a relay phone with no coverage still on the hub's Wi-Fi, a link with no
// connectivity). Such a path tries UDP like a hub's only path. Caller holds
// Daemon.mu.
func alone(now time.Time, ps []fallbackPath, id uint8) bool {
	for _, q := range ps {
		if q.PathID() != id && now.Sub(q.track().workedAt) < udpRetryFirst {
			return false
		}
	}
	return true
}
