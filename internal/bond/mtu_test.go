package bond

import (
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

func TestTunnelMTUCountsUnprobedPaths(t *testing.T) {
	type pathSpec struct {
		state State
		mtu   int
	}
	tests := []struct {
		name  string
		paths []pathSpec
		want  int
	}{
		{"no path", nil, DefaultTunnelMTU},
		{"probed 1452", []pathSpec{{Alive, 1452}}, DefaultTunnelMTU},
		{"probed 1340", []pathSpec{{Alive, 1452}, {Alive, 1340}}, 1340 - IPOverhead},
		{"alive unprobed", []pathSpec{{Alive, 1452}, {Alive, 0}}, MinTunnelMTU},
		{"suspect unprobed", []pathSpec{{Alive, 1452}, {Suspect, 0}}, MinTunnelMTU},
		{"sleeping unprobed", []pathSpec{{Sleeping, 0}}, MinTunnelMTU},
		{"dead unprobed", []pathSpec{{Alive, 1452}, {Dead, 0}}, DefaultTunnelMTU},
		{"dead small", []pathSpec{{Alive, 1452}, {Dead, MinPathMTU}}, DefaultTunnelMTU},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := New(Config{Now: func() time.Time { return t0 }})
			for i, ps := range tt.paths {
				id := uint8(i + 1)
				e.AddPath(id, PathConfig{}, false)
				e.paths[id].state, e.paths[id].mtu = ps.state, ps.mtu
			}
			if got := e.TunnelMTU(); got != tt.want {
				t.Errorf("TunnelMTU %d, want %d", got, tt.want)
			}
		})
	}
}

// pick and pickTwin give a path whose MTU is not probed yet (0) only
// datagrams of up to MinPathMTU bytes.
func TestPickRespectsUnprobedMTU(t *testing.T) {
	tests := []struct {
		name string
		mtu  int
		size int
		want bool
	}{
		{"unprobed, min size", 0, MinPathMTU, true},
		{"unprobed, full size", 0, DefaultTunnelMTU + IPOverhead, false},
		{"probed 1452, full size", 1452, DefaultTunnelMTU + IPOverhead, true},
		{"probed 1340, full size", 1340, DefaultTunnelMTU + IPOverhead, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 50*time.Millisecond)
			te.e.paths[1].mtu = tt.mtu
			if got := te.e.pick(te.now, tt.size, nil, 0, false) != nil; got != tt.want {
				t.Errorf("pick: path chosen %v, want %v", got, tt.want)
			}
			te = newTestEngine(t, 50*time.Millisecond, 50*time.Millisecond)
			te.e.paths[2].mtu = tt.mtu
			if got := te.e.pickTwin(te.now, te.e.paths[1], tt.size, true) != nil; got != tt.want {
				t.Errorf("pickTwin: path chosen %v, want %v", got, tt.want)
			}
		})
	}
}

// probesSent returns the MTU probes (padded PINGs) sent on a path, by outer
// size, with their timestamps.
func (te *testEngine) probesSent(id uint8) map[int][]uint64 {
	out := map[int][]uint64{}
	for _, d := range te.sent[id] {
		for _, f := range d {
			if p, ok := f.(*wire.Ping); ok && p.Padding > 0 {
				size := DatagramOverhead + frameSize(p)
				out[size] = append(out[size], p.TS)
			}
		}
	}
	return out
}

// The MinPathMTU probe follows a round only when nothing bigger got through
// within a PONG timeout: a normal path sends no more probes than before.
func TestFloorProbe(t *testing.T) {
	tests := []struct {
		name      string
		answer    int // probe size whose PONG comes back, 0 = none
		wantFloor int // MinPathMTU probes sent
		wantMTU   int
	}{
		{"1452 got through", 1452, 0, 1452},
		{"1280 got through", 1280, 0, 1280},
		{"nothing got through", 0, 1, MinPathMTU},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 50*time.Millisecond)
			te.e.paths[1].mtu = 0
			te.e.Tick()
			if n := len(te.probesSent(1)); n != len(probeSizes) {
				t.Fatalf("%d probe sizes in the first round, want %d", n, len(probeSizes))
			}
			pong := func(size int) {
				for _, ts := range te.probesSent(1)[size] {
					te.e.Receive(1, size, []wire.Frame{&wire.Pong{TS: ts, ProbeLen: uint16(size)}})
				}
			}
			if tt.answer > 0 {
				pong(tt.answer)
			}
			te.now = te.now.Add(400 * time.Millisecond) // past the PONG timeout (300 ms)
			te.e.Tick()
			if got := len(te.probesSent(1)[MinPathMTU]); got != tt.wantFloor {
				t.Fatalf("%d floor probes, want %d", got, tt.wantFloor)
			}
			pong(MinPathMTU)
			if got := te.e.paths[1].mtu; got != tt.wantMTU {
				t.Errorf("path MTU %d, want %d", got, tt.wantMTU)
			}
		})
	}
}

// A path whose MTU lies between MinPathMTU and the smallest probe step
// (Android 464XLAT: IPv4 MTU 1252, UDP payload 1224) learns MinPathMTU in
// the first round (from the floor probe that follows when nothing bigger got
// through), on both sides; before, every probe failed and the MTU stayed
// unknown until the rounds ran out ~9 s later. A path below the floor still
// ends at MinPathMTU after the last round.
func TestSimSmallPathMTU(t *testing.T) {
	tests := []struct {
		name    string
		linkMTU int
		after   time.Duration
		want    int
	}{
		{"clatd 1224", 1224, 2 * time.Second, MinPathMTU},
		{"464XLAT 1260", 1260, 2 * time.Second, MinPathMTU},
		{"1279", 1279, 2 * time.Second, MinPathMTU},
		{"1300", 1300, 2 * time.Second, 1280},
		{"below the floor", 1200, 2 * time.Second, 0},
		{"below the floor, rounds over", 1200, 12 * time.Second, MinPathMTU},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			specs := []linkSpec{{mbps: 8, rtt: 60 * time.Millisecond}, {mbps: 8, rtt: 60 * time.Millisecond, mtu: tt.linkMTU}}
			s := newSim(t, specs)
			s.run(tt.after)
			for _, n := range []*node{s.a, s.b} {
				if got := s.pathStats(n, 2).MTU; got != tt.want {
					t.Errorf("path MTU %d after %v, want %d", got, tt.after, tt.want)
				}
			}
		})
	}
}

// A 464XLAT path (every probe of 1280 B or more lost) joins while full-size
// packets flow. Before its MTU is known it must get no datagram above
// MinPathMTU and the tunnel MTU must already count it as MinPathMTU: the old
// code sent full-size datagrams into it for ~9 s (until the probe rounds
// ran out) and the carrier dropped every one of them.
func TestSimUnprobedPathGetsNoBigPackets(t *testing.T) {
	specs := []linkSpec{
		{mbps: 20, rtt: 40 * time.Millisecond},
		{mbps: 8, rtt: 50 * time.Millisecond, mtu: 1260},
	}
	s := newSim(t, specs)
	s.setLink(2, false)
	s.run(time.Second)
	s.startSource(s.a, 6, 1300, time.Hour)
	s.run(4 * time.Second)
	skipped := s.b.e.Stats().Skipped
	s.setLink(2, true)
	for range 1000 {
		s.run(5 * time.Millisecond)
		if st, _ := s.a.e.PathState(2); st == Alive {
			break
		}
	}
	if st, _ := s.a.e.PathState(2); st != Alive {
		t.Fatalf("path 2 %v, want alive", st)
	}
	if got := s.pathStats(s.a, 2).MTU; got != 0 {
		t.Fatalf("path 2 MTU %d right after ALIVE, want 0 (still probing)", got)
	}
	if got := s.a.e.TunnelMTU(); got != MinTunnelMTU {
		t.Errorf("tunnel MTU %d with an unprobed path, want %d", got, MinTunnelMTU)
	}
	s.run(10 * time.Second)
	p2 := s.pathStats(s.a, 2)
	t.Logf("path 2: mtu %d, data %d B, lost %d; receiver skipped %d", p2.MTU, p2.TxData, p2.Lost, s.b.e.Stats().Skipped-skipped)
	if p2.Lost > 0 {
		t.Errorf("path 2 lost %d data packets, want 0", p2.Lost)
	}
	if n := s.b.e.Stats().Skipped - skipped; n > 0 {
		t.Errorf("receiver skipped %d seqs, want 0", n)
	}
	if p2.MTU != MinPathMTU {
		t.Errorf("path 2 MTU %d after the probes, want %d", p2.MTU, MinPathMTU)
	}
}

// CachedIPLimit reports, as of the last Tick and without the lock, the
// largest IP packet a live data path can carry: the cap while a live path
// is unprobed (the server must not answer ICMP for a packet the engine
// would only hold for a moment), the largest path, not the smallest.
func TestCachedIPLimit(t *testing.T) {
	te := newTestEngine(t, 50*time.Millisecond) // one ALIVE path, MTU 1452
	e := te.e
	steps := []struct {
		name string
		set  func()
		want int
	}{
		{"probed 1452", func() {}, DefaultTunnelMTU},
		{"probed 1340", func() { e.paths[1].mtu = 1340 }, 1340 - IPOverhead},
		{"second path unprobed", func() { e.AddPath(2, PathConfig{}, true) }, DefaultTunnelMTU},
		{"second path probed 1224", func() { e.paths[2].mtu = MinPathMTU }, 1340 - IPOverhead},
		{"first path dead", func() { e.paths[1].state = Dead }, MinTunnelMTU},
		{"no live path", func() { e.paths[2].state = Dead }, DefaultTunnelMTU},
	}
	if got := e.CachedIPLimit(); got != DefaultTunnelMTU {
		t.Fatalf("new engine: CachedIPLimit %d, want %d", got, DefaultTunnelMTU)
	}
	for _, st := range steps {
		before := e.CachedIPLimit()
		st.set()
		if got := e.CachedIPLimit(); got != before {
			t.Errorf("%s: CachedIPLimit %d before the Tick, want the old %d", st.name, got, before)
		}
		e.Tick()
		if got := e.CachedIPLimit(); got != st.want {
			t.Errorf("%s: CachedIPLimit %d, want %d", st.name, got, st.want)
		}
		// The limit and fitsNoPath agree: a packet above it fits no path.
		if lim := e.CachedIPLimit(); lim < DefaultTunnelMTU && !e.fitsNoPath(IPOverhead+lim+1) {
			t.Errorf("%s: a %d-byte packet still fits a path", st.name, lim+1)
		}
	}
}
