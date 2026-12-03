package hub

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
	"github.com/zyndata/cross-stream/internal/control"
	"github.com/zyndata/cross-stream/internal/datacap"
	"github.com/zyndata/cross-stream/internal/session"
)

// A local link's joined / left events follow what it carries: joined once
// its path is ALIVE, left only after a joined. A link that reconnects
// without ever carrying data (no hairpin NAT, captive portal) sends none;
// before, every connection sent joined and every failure left.
func TestLocalLinkEvents(t *testing.T) {
	const pid = 209
	type step struct {
		op    string // "up", "down", "stop", "tick" (path not ALIVE), "alive" (tick, path ALIVE), "snap" (take a tick's snapshot), "stale" (tick with that snapshot, ALIVE)
		after []string
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"never alive: silent", []step{{"up", nil}, {"tick", nil}, {"tick", nil}, {"down", nil}}},
		{"reconnect loop without data: silent", []step{
			{"up", nil}, {"tick", nil}, {"down", nil},
			{"up", nil}, {"tick", nil}, {"down", nil},
			{"up", nil}, {"tick", nil}, {"down", nil}}},
		{"joined when alive, once", []step{
			{"up", nil}, {"tick", nil}, {"alive", []string{EvRelayJoined}}, {"alive", nil}, {"tick", nil}, {"alive", nil},
			{"down", []string{EvRelayLeft}}}},
		{"alive, then reconnects that never work", []step{
			{"up", nil}, {"alive", []string{EvRelayJoined}}, {"down", []string{EvRelayLeft}},
			{"up", nil}, {"tick", nil}, {"down", nil},
			{"up", nil}, {"alive", []string{EvRelayJoined}}}},
		{"stopped after it worked", []step{{"up", nil}, {"alive", []string{EvRelayJoined}}, {"stop", []string{EvRelayLeft}}}},
		{"stopped before it worked", []step{{"up", nil}, {"stop", nil}}},
		{"no tick before down: no stale joined", []step{{"up", nil}, {"down", nil}, {"alive", nil}}},
		{"snapshot of the previous connection: no joined", []step{
			{"up", nil}, {"alive", []string{EvRelayJoined}}, {"snap", nil}, {"down", []string{EvRelayLeft}},
			{"up", nil}, {"stale", nil}, {"alive", []string{EvRelayJoined}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDaemon(t, shortTemp(t), DaemonConfig{})
			ch, cancel := d.events.subscribe()
			defer cancel()
			lp := &localPath{d: d, id: "u9", pid: pid}
			lps := []*localPath{lp}
			var snap map[*localPath]uint64
			for i, s := range tt.steps {
				switch s.op {
				case "up":
					d.localUp(lp)
				case "down":
					d.localDown(lp, false)
				case "stop":
					d.localDown(lp, true)
				case "tick":
					d.announceLocal(lps, connGens(lps), map[uint8]bool{pid: false})
				case "alive":
					d.announceLocal(lps, connGens(lps), map[uint8]bool{pid: true})
				case "snap":
					snap = connGens(lps)
				case "stale":
					d.announceLocal(lps, snap, map[uint8]bool{pid: true})
				}
				if got := drain(ch); !slices.Equal(got, s.after) {
					t.Fatalf("step %d (%s): events %v, want %v", i, s.op, got, s.after)
				}
			}
		})
	}
}

// uplinkTick announces a connected local path once its bonded path is
// ALIVE, and the path's drop counts as a failover only after that: a link
// that reconnects without ever carrying data adds none (it added one per
// reconnect, thousands a day, to the usage history's failovers).
func TestUplinkTickAnnouncesLocalLink(t *testing.T) {
	const pid = 209
	d := newTestDaemon(t, shortTemp(t), DaemonConfig{
		PublicIP: func(context.Context, string) (netip.Addr, error) { return netip.Addr{}, errors.New("no STUN in tests") }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.ctx = ctx // noteFailover counts only while the daemon runs
	sess := session.New(41, session.Options{})
	c := &Client{}
	c.init()
	c.sess.Store(sess)
	d.client.Store(c)
	ch, stop := d.events.subscribe()
	defer stop()
	lp := &localPath{d: d, id: "u9", pid: pid, meter: datacap.New(control.Limits{}, time.Now)}
	other := &localPath{d: d, id: "u8", pid: pid - 1, meter: datacap.New(control.Limits{}, time.Now)}
	other.up.Store(true) // the tunnel stays up on another link: a drop is a failover
	d.mu.Lock()
	d.locals = map[string]*localPath{lp.id: lp, other.id: other}
	d.mu.Unlock()
	failovers := func() int { return d.usage.Get("", "", "").Failovers }

	d.localUp(lp) // connected; the session has no such path yet: not ALIVE
	d.uplinkTick(time.Now())
	if got := drain(ch); len(got) != 0 {
		t.Fatalf("connected, not ALIVE: events %v", got)
	}
	sess.Bond().AddPath(pid, bond.PathConfig{}, true)
	d.uplinkTick(time.Now())
	if got := drain(ch); !slices.Equal(got, []string{EvRelayJoined}) {
		t.Fatalf("ALIVE: events %v, want joined", got)
	}
	d.localDown(lp, false)
	if got := drain(ch); !slices.Equal(got, []string{EvRelayLeft}) || failovers() != 1 {
		t.Fatalf("drop after ALIVE: events %v, failovers %d; want left and 1", got, failovers())
	}
	for range 3 { // reconnects that never carry anything (the path stays DEAD)
		d.localUp(lp)
		d.uplinkTick(time.Now())
		d.localDown(lp, false)
	}
	if got := drain(ch); len(got) != 0 || failovers() != 1 {
		t.Fatalf("reconnects without data: events %v, failovers %d; want none and 1", got, failovers())
	}
}
