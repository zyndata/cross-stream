package bond

import (
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// pongDriver answers a test engine's PINGs on path 1 like a peer behind a
// link: each PONG arrives at arrive(sent).
type pongDriver struct {
	te      *testEngine
	arrive  func(sent time.Time) time.Time
	pending []pongDue
	seen    int
	aliveAt time.Time
}

type pongDue struct {
	ts uint64
	at time.Time
}

// step delivers the PONGs due now, runs Tick and schedules the PONGs of the
// PINGs it sent (MTU probes stay unanswered).
func (d *pongDriver) step() {
	te := d.te
	keep := d.pending[:0]
	for _, pd := range d.pending {
		if pd.at.After(te.now) {
			keep = append(keep, pd)
			continue
		}
		te.e.Receive(1, 60, []wire.Frame{&wire.Pong{TS: pd.ts}})
	}
	d.pending = keep
	te.e.Tick()
	for _, fs := range te.sent[1][d.seen:] {
		for _, f := range fs {
			if pg, ok := f.(*wire.Ping); ok && pg.TS&probeTSBit == 0 {
				d.pending = append(d.pending, pongDue{ts: pg.TS, at: d.arrive(te.now)})
			}
		}
	}
	d.seen = len(te.sent[1])
	if st, _ := te.e.PathState(1); st == Alive && d.aliveAt.IsZero() {
		d.aliveAt = te.now
	}
}

// TestDeadPathLatePongs: a DEAD path keeps its pings past the PONG timeout,
// so their late PONGs are RTT samples (a new path at 450 ms or 1.5 s RTT
// stayed DEAD for good: its timeout never left max(2 × 100 ms, 300 ms)), but
// a late PONG never counts toward PongsToAlive: a burst released after a
// stall does not bring the path back by itself, and the path comes back with
// the RTT of its fresh PONGs, not one inflated by the burst.
func TestDeadPathLatePongs(t *testing.T) {
	const tick = 10 * time.Millisecond
	tests := []struct {
		name               string
		rtt                time.Duration
		stallEnd           time.Duration // > 0: no PONG arrives before this (then all at once)
		aliveFrom, aliveBy time.Duration // ALIVE within this window
		srttMin, srttMax   time.Duration // srtt once ALIVE
	}{
		{name: "fast path", rtt: 50 * time.Millisecond, aliveBy: time.Second, srttMax: 60 * time.Millisecond},
		{name: "new path 450 ms", rtt: 450 * time.Millisecond, aliveBy: 3 * time.Second, srttMin: 400 * time.Millisecond, srttMax: 500 * time.Millisecond},
		{name: "new path 1.5 s", rtt: 1500 * time.Millisecond, aliveBy: 6 * time.Second, srttMin: 1400 * time.Millisecond, srttMax: 1600 * time.Millisecond},
		// pings sent at 0..1000 ms all answered at 1.2 s: only the last one
		// is in time, so two more PONGs are needed (at 1.22 and 1.42 s)
		{name: "late burst after a stall", rtt: 20 * time.Millisecond, stallEnd: 1200 * time.Millisecond,
			aliveFrom: 1300 * time.Millisecond, aliveBy: 1600 * time.Millisecond, srttMax: 30 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t)
			te.e.AddPath(1, PathConfig{}, false)
			start := te.now
			d := &pongDriver{te: te, arrive: func(sent time.Time) time.Time {
				return later(sent.Add(tt.rtt), start.Add(tt.stallEnd))
			}}
			p := te.e.paths[1]
			var srtt time.Duration
			for end := start.Add(tt.aliveBy); !te.now.After(end) && d.aliveAt.IsZero(); te.now = te.now.Add(tick) {
				d.step()
				srtt = p.rtt.srtt
			}
			if d.aliveAt.IsZero() {
				t.Fatalf("still %v after %v (srtt %v), want alive", p.state, tt.aliveBy, srtt)
			}
			t.Logf("alive after %v, srtt %v", d.aliveAt.Sub(start), srtt)
			if at := d.aliveAt.Sub(start); at < tt.aliveFrom {
				t.Errorf("alive after %v, want not before %v (late PONGs counted)", at, tt.aliveFrom)
			}
			if srtt < tt.srttMin || srtt > tt.srttMax {
				t.Errorf("srtt %v once alive, want %v..%v", srtt, tt.srttMin, tt.srttMax)
			}
		})
	}
}

// TestSimDeadPathBackSlower: path 2 of two 40 ms paths goes down for 2 s and
// comes back with a higher RTT. Both sides must take it back: before, at
// 350 ms or more (above max(2 × 40 ms, 300 ms)) it stayed DEAD for good on
// the hub and on the server.
func TestSimDeadPathBackSlower(t *testing.T) {
	for _, back := range []time.Duration{200 * time.Millisecond, 350 * time.Millisecond, 700 * time.Millisecond} {
		t.Run(back.String(), func(t *testing.T) {
			s := newSim(t, []linkSpec{
				{mbps: 10, rtt: 40 * time.Millisecond},
				{mbps: 10, rtt: 40 * time.Millisecond},
			})
			s.run(12 * time.Second) // past the new paths' fast probing
			s.setLink(2, false)
			s.run(2 * time.Second)
			for _, n := range []*node{s.a, s.b} {
				if st, _ := n.e.PathState(2); st != Dead {
					t.Fatalf("path 2 %v after 2 s down, want dead", st)
				}
			}
			s.a.out[2].delay, s.b.out[2].delay = back/2, back/2
			s.setLink(2, true)
			s.run(20 * time.Second)
			for i, n := range []*node{s.a, s.b} {
				if st, _ := n.e.PathState(2); st != Alive {
					t.Errorf("side %d: path 2 %v 20 s after it came back at %v RTT, want alive (srtt %v)",
						i, st, back, n.e.paths[2].rtt.srtt)
				}
			}
		})
	}
}

// TestSimStallRecoveryNotGuarded: both directions of path 2 (of two 40 ms
// paths, 4 Mb/s load) stall, then release everything at once. The late PONGs
// of the stall must not leave the path guarded (srtt far above path 1) once
// it is back: its RTT estimate restarts from the PONG that revived it (with
// the late PONGs as plain samples a 3 s stall left it unusable for 4.4 s).
// A killed path probes fast, so it is back ~3 PING intervals after the stall
// (with 1 s probes: 1.8–2.3 s).
func TestSimStallRecoveryNotGuarded(t *testing.T) {
	for _, stall := range []time.Duration{900 * time.Millisecond, 1500 * time.Millisecond, 3 * time.Second} {
		t.Run(stall.String(), func(t *testing.T) {
			s := newSim(t, []linkSpec{
				{mbps: 10, rtt: 40 * time.Millisecond},
				{mbps: 10, rtt: 40 * time.Millisecond},
			})
			s.startSource(s.a, 4, pktSize, time.Minute)
			s.run(12 * time.Second)
			end := s.now.Add(stall)
			s.a.out[2].lastArrival, s.b.out[2].lastArrival = end, end // FIFO: nothing arrives before end
			s.run(stall)
			if st, _ := s.a.e.PathState(2); st != Dead {
				t.Fatalf("path 2 %v after a %v stall, want dead", st, stall)
			}
			usable := time.Duration(-1)
			for s.now.Sub(end) < 10*time.Second {
				s.run(10 * time.Millisecond)
				if p := s.a.e.paths[2]; p.state == Alive && !p.guarded {
					usable = s.now.Sub(end)
					break
				}
			}
			t.Logf("usable %v after the stall", usable)
			if usable < 0 || usable > time.Second {
				t.Errorf("path 2 alive and unguarded %v after the stall, want within 1 s (srtt %v)", usable, s.a.e.paths[2].rtt.srtt)
			}
		})
	}
}

// TestSimKilledPathFastProbe: path 2 of two 40 ms paths (4 Mb/s load) is cut
// for 1.2 s three times, 5 s apart. The engine kills it each time; after the
// first outage it must be back on both sides within ~3 PING intervals of the
// link's return (before: probed every 1 s, back after 2.6 s), while the
// anti-flap penalty (6, then 12 PONGs) keeps a multi-second hold-down for the
// next ones.
func TestSimKilledPathFastProbe(t *testing.T) {
	const step = 10 * time.Millisecond
	s := newSim(t, []linkSpec{
		{mbps: 10, rtt: 40 * time.Millisecond},
		{mbps: 10, rtt: 40 * time.Millisecond},
	})
	s.startSource(s.a, 4, pktSize, time.Minute)
	s.run(12 * time.Second) // past the new paths' fast probing
	tests := []struct {
		name     string
		min, max time.Duration // from the link's return to ALIVE on both sides
	}{
		{"first outage", 0, 1200 * time.Millisecond},
		{"second outage (6 PONGs)", 4 * time.Second, 8 * time.Second},
		{"third outage (12 PONGs)", 9 * time.Second, 15 * time.Second},
	}
	for _, tt := range tests {
		s.setLink(2, false)
		s.run(1200 * time.Millisecond)
		for i, n := range []*node{s.a, s.b} {
			if st, _ := n.e.PathState(2); st != Dead {
				t.Fatalf("%s: side %d path 2 %v after 1.2 s down, want dead", tt.name, i, st)
			}
		}
		s.setLink(2, true)
		up := s.now
		back := time.Duration(-1)
		for s.now.Sub(up) < 20*time.Second {
			s.run(step)
			sa, _ := s.a.e.PathState(2)
			sb, _ := s.b.e.PathState(2)
			if sa == Alive && sb == Alive {
				back = s.now.Sub(up)
				break
			}
		}
		t.Logf("%s: back after %v", tt.name, back)
		if back < tt.min || back > tt.max {
			t.Errorf("%s: path 2 alive %v after the link came back, want %v..%v", tt.name, back, tt.min, tt.max)
		}
		s.run(max(5*time.Second-back, 0))
	}
}
