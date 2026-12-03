package bond

import (
	"testing"
	"time"
)

// ReprobeMTU forgets a path's MTU (the path counts as MinPathMTU at once) and
// starts the probe rounds again: after the delay on a live path, when it
// comes back on a DEAD one.
func TestReprobeMTU(t *testing.T) {
	tests := []struct {
		name  string
		dead  bool
		after time.Duration
	}{
		{"alive, at once", false, 0},
		{"alive, after 1 s", false, time.Second},
		{"dead", true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 50*time.Millisecond)
			p := te.e.paths[1]
			te.e.Tick() // mtu 1452: the round ends without probes
			if tt.dead {
				te.e.MarkDead(1)
			}
			te.e.ReprobeMTU(1, tt.after)
			if p.mtu != 0 {
				t.Fatalf("MTU %d after ReprobeMTU, want 0", p.mtu)
			}
			if got := te.e.TunnelMTU(); !tt.dead && got != MinTunnelMTU {
				t.Errorf("tunnel MTU %d while re-probing, want %d", got, MinTunnelMTU)
			}
			rounds := func() int { return len(te.probesSent(1)[probeSizes[0]]) }
			if tt.after > 0 {
				te.now = te.now.Add(tt.after / 2)
				te.e.Tick()
				if n := rounds(); n != 0 {
					t.Fatalf("%d probe rounds before the delay ran out", n)
				}
				te.now = te.now.Add(tt.after / 2)
			}
			te.e.Tick()
			want := 1
			if tt.dead {
				want = 0
			}
			if n := rounds(); n != want {
				t.Fatalf("%d probe rounds, want %d", n, want)
			}
			if tt.dead { // back alive: the rounds start
				te.e.AddPath(1, PathConfig{}, true)
				te.e.Tick()
				if n := rounds(); n != 1 {
					t.Fatalf("%d probe rounds after the path came back, want 1", n)
				}
			}
		})
	}
}

// A path that learned 1452 over a TCP/WSS endpoint (every probe passes)
// moves to UDP on another route. Re-probed on both sides (the hub and the
// server do it on the move), it learns the route's MTU and full-size
// datagrams are never sent into a route that drops them. Before, the
// stream's 1452 stayed: on a 464XLAT route every full-size datagram was lost
// while PINGs kept the path ALIVE.
func TestSimReprobeAfterMove(t *testing.T) {
	tests := []struct {
		name     string
		routeMTU int // UDP payload limit after the move, 0 = none
		after    time.Duration
		wantMTU  int
	}{
		{"464XLAT route", 1224, 0, MinPathMTU},
		{"464XLAT route, relay delay", 1224, time.Second, MinPathMTU},
		{"1400 route", 1400, 0, 1400},
		{"same MTU", 0, 0, 1452},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSim(t, []linkSpec{{mbps: 20, rtt: 40 * time.Millisecond}, {mbps: 8, rtt: 50 * time.Millisecond}})
			s.run(3 * time.Second)
			if got := s.pathStats(s.a, 2).MTU; got != 1452 {
				t.Fatalf("path 2 MTU %d before the move, want 1452", got)
			}
			s.a.out[2].mtu, s.b.out[2].mtu = tt.routeMTU, tt.routeMTU
			for _, n := range []*node{s.a, s.b} {
				n.e.ReprobeMTU(2, tt.after)
				n.poke()
			}
			skipped := s.b.e.Stats().Skipped
			s.startSource(s.a, 6, 1300, time.Hour)
			s.run(5 * time.Second)
			for _, n := range []*node{s.a, s.b} {
				if got := s.pathStats(n, 2).MTU; got != tt.wantMTU {
					t.Errorf("path 2 MTU %d after the move, want %d", got, tt.wantMTU)
				}
			}
			p2 := s.pathStats(s.a, 2)
			t.Logf("path 2: mtu %d, data %d B, lost %d; tunnel MTU %d", p2.MTU, p2.TxData, p2.Lost, s.a.e.TunnelMTU())
			if p2.Lost > 0 {
				t.Errorf("path 2 lost %d data packets, want 0", p2.Lost)
			}
			if n := s.b.e.Stats().Skipped - skipped; n > 0 {
				t.Errorf("receiver skipped %d seqs, want 0", n)
			}
			if want := min(DefaultTunnelMTU, tt.wantMTU-IPOverhead); s.a.e.TunnelMTU() != want {
				t.Errorf("tunnel MTU %d, want %d", s.a.e.TunnelMTU(), want)
			}
		})
	}
}
