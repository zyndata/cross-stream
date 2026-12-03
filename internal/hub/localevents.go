package hub

import (
	"sync"
	"time"
)

// linkEvents is when a local link's relay_joined / relay_left events go out
// (desktop notifications) and when its drop counts as a failover. They
// follow the bonded path, not the socket: a link joins once its path is
// ALIVE, and leaves (and counts a failover) only after it joined. A link
// that connects but never carries anything (the server's own network
// without hairpin NAT, a captive portal, no data) reconnects every few
// seconds; announcing each connection showed "connected" and "disconnected"
// every 5 min (the GUI's limit per type) and counted thousands of failovers
// a day while it never worked. In DIRECT mode no path comes ALIVE, so local
// links send no events there (the mode notification covers it).
type linkEvents struct {
	mu        sync.Mutex // also held while the event goes out: joined and left keep their order
	connected bool       // between localUp and localDown
	announced bool       // relay_joined sent for this connection
	gen       uint64     // connections so far: an ALIVE snapshot applies to one connection only
}

// localUp adds a connected local path to the session. Its relay_joined
// follows when the path comes ALIVE (announceLocal).
func (d *Daemon) localUp(lp *localPath) {
	lp.ev.mu.Lock()
	lp.ev.connected, lp.ev.announced = true, false
	lp.ev.gen++
	lp.ev.mu.Unlock()
	lp.up.Store(true)
	l, ok := d.upReg.Get(lp.id)
	if c := d.client.Load(); c != nil && ok {
		c.AddPath(lp.pid, lp.addr, lp, uplinkConfig(l))
	}
}

// localDown takes a local path out of the session: removed (PATH_GONE)
// when stopped, DEAD and probed when only its connection failed. When the
// connection was announced it sends relay_left and counts a failover.
func (d *Daemon) localDown(lp *localPath, stopped bool) {
	if !lp.up.Swap(false) {
		return
	}
	reason := "connection lost"
	if c := d.client.Load(); c != nil {
		if stopped {
			c.RemovePath(lp.pid)
			reason = "stopped"
			if w := lp.stopWhy.Load(); w != nil {
				reason = *w
			}
		} else {
			c.PathLost(lp.pid)
		}
	}
	if ds := d.directStack(); ds != nil && stopped {
		ds.ResetRelay(lp.id)
	}
	lp.ev.mu.Lock()
	announced := lp.ev.announced
	lp.ev.connected, lp.ev.announced = false, false
	if announced {
		l, _ := d.upReg.Get(lp.id)
		d.emit(Event{Type: EvRelayLeft, Relay: lp.id, Name: l.Name, Reason: reason})
	}
	lp.ev.mu.Unlock()
	if announced { // outside ev.mu: noteFailover takes d.mu
		d.noteFailover(time.Now())
	}
}

// connGens records each path's connection before an ALIVE snapshot is
// taken (uplinkTick), so announceLocal applies it to that connection only.
func connGens(lps []*localPath) map[*localPath]uint64 {
	gens := make(map[*localPath]uint64, len(lps))
	for _, lp := range lps {
		lp.ev.mu.Lock()
		gens[lp] = lp.ev.gen
		lp.ev.mu.Unlock()
	}
	return gens
}

// announceLocal (uplinkTick, once a second) sends relay_joined for each
// connected local path that is ALIVE and not announced yet. alive was taken
// after gens: a connection that started since (a fast redial while the
// tick waited for upMu) is left to the next tick, not judged by the state
// of the connection before it.
func (d *Daemon) announceLocal(lps []*localPath, gens map[*localPath]uint64, alive map[uint8]bool) {
	for _, lp := range lps {
		g, ok := gens[lp]
		if !ok || !alive[lp.pid] {
			continue
		}
		lp.ev.mu.Lock()
		if lp.ev.connected && !lp.ev.announced && lp.ev.gen == g {
			lp.ev.announced = true
			l, _ := d.upReg.Get(lp.id)
			d.emit(Event{Type: EvRelayJoined, Relay: lp.id, Name: l.Name})
		}
		lp.ev.mu.Unlock()
	}
}
