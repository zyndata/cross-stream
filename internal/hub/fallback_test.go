package hub

import (
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
)

// fallbackDaemon is a Daemon with n local paths u1… (path ids 1…) on the
// first of eps, for endpointFallback tests: no sockets, a move only kicks
// the path.
func fallbackDaemon(eps []string, n int) (*Daemon, []*localPath) {
	d := &Daemon{log: slog.New(slog.DiscardHandler), relays: map[string]*relayPath{},
		locals: map[string]*localPath{}, lastEP: map[string]string{}, enr: &Enrollment{Endpoints: eps}}
	lps := make([]*localPath, n)
	for i := range lps {
		lp := &localPath{d: d, id: fmt.Sprintf("u%d", i+1), pid: uint8(i + 1), kick: make(chan struct{}, 1)}
		lp.setEP(eps[0])
		d.locals[lp.id] = lp
		lps[i] = lp
	}
	return d, lps
}

// pathTick is one path's bond state at a 1-s tick.
type pathTick struct {
	state  bond.State
	streak int // PONGs in a row (DEAD: on the way back)
	needed int // PONGs to come back from DEAD (anti-flap)
}

// TestEndpointFallbackKeepsRecoveringPath: a DEAD path that gets PONGs again
// (on its way back to ALIVE) keeps its endpoint, and its dead time starts
// again at the last tick it had them, for at most its PONGs at the DEAD
// probe rate plus 2 s from the first such tick. 2026-12-02: the S23's UDP
// path got its first server packet 0.35 s before the tick that moved it to
// TCP (it was 2 PONGs into its 3), and it stayed on TCP for 12.5 min.
func TestEndpointFallbackKeepsRecoveringPath(t *testing.T) {
	const udp, tcp = "udp://192.0.2.1:51900", "tcp://192.0.2.1:51900"
	dead, alive := pathTick{bond.Dead, 0, 3}, pathTick{bond.Alive, 0, 3}
	back, back12 := pathTick{bond.Dead, 2, 3}, pathTick{bond.Dead, 2, bond.MaxPongsToAlive}
	rep := func(n int, p pathTick) []pathTick {
		out := make([]pathTick, n)
		for i := range out {
			out[i] = p
		}
		return out
	}
	seq := func(parts ...[]pathTick) []pathTick {
		var out []pathTick
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	flap := func(n int) []pathTick { // PONGs, but a ping is missed every third tick
		var out []pathTick
		for range n {
			out = append(out, back, back, dead)
		}
		return out
	}
	tests := []struct {
		name   string
		ticks  []pathTick // u1, one per second; u2 stays ALIVE
		moveAt int        // tick of the move to TCP (-1 = none)
	}{
		{"dead 5 s: moves", rep(7, dead), 5},
		{"PONGs at the move tick: stays", seq(rep(5, dead), rep(1, back), rep(3, alive)), -1},
		{"slow comeback (anti-flap): stays", seq(rep(5, dead), rep(11, back12), rep(2, alive)), -1},
		{"PONGs stop: dead time from the last", seq(rep(4, dead), rep(1, back), rep(6, dead)), 9},
		// Held 5 s (3 PONGs + 2 s) from tick 5, then 5 s dead time: before,
		// held for as long as PONGs came.
		{"PONGs that never bring it back: moves", seq(rep(5, dead), rep(15, back)), 14},
		{"anti-flap comeback that never ends: moves", seq(rep(5, dead), rep(25, back12)), 23},
		{"streak broken again and again: moves", seq(rep(5, dead), flap(8)), 14},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, lps := fallbackDaemon([]string{udp, tcp}, 2)
			t0 := time.Unix(1_700_000_000, 0)
			moved := -1
			for i, u1 := range tc.ticks {
				st := bond.Stats{Paths: []bond.PathStats{
					{ID: 1, State: u1.state.String(), PongStreak: u1.streak, PongsNeeded: u1.needed},
					{ID: 2, State: bond.Alive.String()},
				}}
				d.endpointFallback(t0.Add(time.Duration(i)*time.Second), st)
				if lps[0].ep == tcp && moved < 0 {
					moved = i
				}
			}
			if moved != tc.moveAt {
				t.Fatalf("moved to TCP at tick %d, want %d", moved, tc.moveAt)
			}
		})
	}
	// A UDP try whose PONGs come but never bring the path back returns to
	// TCP; before, it stayed on the try for as long as PONGs came.
	t.Run("UDP try with PONGs that never bring it back: back to TCP", func(t *testing.T) {
		d, lps := fallbackDaemon([]string{udp, tcp}, 2)
		lps[0].setEP(tcp)
		t0 := time.Unix(1_700_000_000, 0)
		back := -1
		for s := 0; s <= 700; s++ {
			u1 := alive
			if lps[0].ep == udp {
				u1 = back12
			}
			st := bond.Stats{Paths: []bond.PathStats{
				{ID: 1, State: u1.state.String(), PongStreak: u1.streak, PongsNeeded: u1.needed},
				{ID: 2, State: bond.Alive.String()},
			}}
			d.endpointFallback(t0.Add(time.Duration(s)*time.Second), st)
			if s > 600 && lps[0].ep == tcp && back < 0 {
				back = s
			}
		}
		// try at 600; held 14 s from 601, then 5 s dead
		if back != 619 {
			t.Fatalf("back on TCP at %d s, want 619", back)
		}
	})
}

// TestEndpointFallbackOneTryAtATime: two paths on TCP whose UDP tries fall
// due on the same tick, on carriers that block UDP. Before, both saw the
// other as working in the tick's snapshot and both left TCP at once: the
// hub was offline ~5 s at every try.
func TestEndpointFallbackOneTryAtATime(t *testing.T) {
	const udp, tcp = "udp://192.0.2.1:51900", "tcp://192.0.2.1:51900"
	d, lps := fallbackDaemon([]string{udp, tcp}, 2)
	for _, lp := range lps {
		lp.setEP(tcp)
	}
	t0 := time.Unix(1_700_000_000, 0)
	tries := map[string]int{}
	for s := 0; s <= 1300; s++ {
		st := bond.Stats{}
		for _, lp := range lps {
			state := bond.Alive
			if lp.ep == udp { // blocked
				state = bond.Dead
			}
			st.Paths = append(st.Paths, bond.PathStats{ID: lp.pid, State: state.String()})
		}
		was := []string{lps[0].ep, lps[1].ep}
		d.endpointFallback(t0.Add(time.Duration(s)*time.Second), st)
		if lps[0].ep == udp && lps[1].ep == udp {
			t.Fatalf("+%d s: both paths on the blocked UDP endpoint", s)
		}
		for i, lp := range lps {
			if was[i] == tcp && lp.ep == udp {
				tries[lp.id]++
			}
		}
	}
	if tries["u1"] == 0 || tries["u2"] == 0 {
		t.Fatalf("UDP tries %v, want both paths to try", tries)
	}
}

// TestEndpointFallbackUDPRetry runs endpointFallback second by second: the
// UDP try of a path on a fallback endpoint runs with a SLEEPING backup, on
// a hub's only path and next to paths that have not worked for 10 min,
// waits (its time kept) while no other path works, comes 30 s after a
// fallback move while another path carried the traffic, and a failed try
// goes back even when no path is ALIVE.
func TestEndpointFallbackUDPRetry(t *testing.T) {
	const udp, tcp = "udp://192.0.2.1:51900", "tcp://192.0.2.1:51900"
	type check struct {
		at int    // second
		ep string // u1's endpoint after that tick
	}
	tests := []struct {
		name   string
		paths  int
		start  string
		states func(s int) (u1, u2 bond.State) // u2 unused with one path
		checks []check
	}{
		{"SLEEPING backup: the try runs", 2, tcp,
			func(int) (bond.State, bond.State) { return bond.Alive, bond.Sleeping },
			[]check{{599, tcp}, {600, udp}}}, // before: never
		{"only path after a server outage: back to UDP", 1, udp,
			func(s int) (bond.State, bond.State) {
				if s < 20 {
					return bond.Dead, bond.Dead
				}
				return bond.Alive, bond.Dead
			},
			[]check{{14, udp}, {15, tcp}, {619, tcp}, {620, udp}, {700, udp}}}, // before: TCP for good
		{"failed try with no ALIVE path goes back", 2, tcp,
			func(s int) (bond.State, bond.State) {
				if s <= 600 {
					return bond.Alive, bond.Alive
				}
				return bond.Dead, bond.Sleeping
			},
			[]check{{600, udp}, {605, udp}, {606, tcp}, {1800, tcp}}}, // before: stuck on the dead UDP
		// 2026-12-02 on the Dell: the S23 without connectivity moved to TCP,
		// came alive there, and the modem was dead for 52 s.
		{"moved off a dead link: short try, deferred while the other is dead", 2, udp,
			func(s int) (bond.State, bond.State) {
				u1, u2 := bond.Alive, bond.Alive
				if s < 6 {
					u1 = bond.Dead
				}
				if s >= 20 && s < 72 {
					u2 = bond.Dead
				}
				return u1, u2
			},
			[]check{{5, tcp}, {35, tcp}, {71, tcp}, {72, udp}, {100, udp}}}, // before: at 672 s
		// The other path runs but never works (a relay phone with no
		// coverage still on the hub's Wi-Fi): after 10 min it no longer
		// holds the try back.
		{"next to a path that never works: the try runs", 2, tcp,
			func(int) (bond.State, bond.State) { return bond.Alive, bond.Dead },
			[]check{{599, tcp}, {600, udp}}}, // before: never
		{"next to a path that died: 10 min after it last worked", 2, tcp,
			func(s int) (bond.State, bond.State) {
				if s < 100 {
					return bond.Alive, bond.Alive
				}
				return bond.Alive, bond.Dead
			},
			[]check{{600, tcp}, {698, tcp}, {699, udp}}}, // before: never
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, lps := fallbackDaemon([]string{udp, tcp}, tc.paths)
			lps[0].setEP(tc.start)
			t0 := time.Unix(1_700_000_000, 0)
			last := tc.checks[len(tc.checks)-1].at
			eps := make(map[int]string, last+1)
			for s := 0; s <= last; s++ {
				u1, u2 := tc.states(s)
				st := bond.Stats{Paths: []bond.PathStats{{ID: 1, State: u1.String()}}}
				if tc.paths > 1 {
					st.Paths = append(st.Paths, bond.PathStats{ID: 2, State: u2.String()})
				}
				d.endpointFallback(t0.Add(time.Duration(s)*time.Second), st)
				eps[s] = lps[0].ep
			}
			for _, c := range tc.checks {
				if eps[c.at] != c.ep {
					t.Errorf("+%d s: u1 on %s, want %s", c.at, eps[c.at], c.ep)
				}
			}
		})
	}
}
