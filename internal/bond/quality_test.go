package bond

import (
	"slices"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// TestGuardMargin: a path is far from the best path above 3 × its srtt (or
// above 500 ms), released below 0.8 × that, exactly like the phase 10
// guard. A far path is guarded only when it is also more than
// GuardEnterMargin above the best path, released below 0.8 × that limit
// (0.8 × best + GuardMargin); otherwise it is overflow-only.
func TestGuardMargin(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	if h := holdTime(ms(15), ms(15)+GuardMargin); h != MaxHold {
		t.Errorf("hold at a GuardMargin spread %v, want MaxHold", h)
	}
	if h := holdTime(ms(15), ms(14)+GuardMargin); h >= MaxHold {
		t.Errorf("hold just under a GuardMargin spread %v, want < MaxHold", h)
	}
	if want := time.Duration(float64(GuardMargin) / GuardRelease); GuardEnterMargin != want {
		t.Errorf("GuardEnterMargin %v, want GuardMargin / GuardRelease = %v", GuardEnterMargin, want)
	}
	const (
		normal   = "normal"
		overflow = "overflow-only"
		guarded  = "guarded"
	)
	for _, tt := range []struct {
		name       string
		best, srtt time.Duration
		before     string
		want       string
	}{
		{"LTE next to a 15 ms link", ms(15), ms(70), normal, overflow},
		{"guarded LTE path at its idle RTT is released", ms(15), ms(70), guarded, overflow},
		// review #26 follow-up: guarded by a load spike, then idle at 136 ms
		// next to a loaded 22 ms short-buffer link (0.8 × (22 + 140) = 130)
		{"guarded 120 ms relay at its idle RTT is released", ms(22), ms(136), guarded, overflow},
		{"loaded 120 ms relay is not guarded again", ms(22), ms(164), overflow, overflow},
		{"170 ms above the best", ms(15), ms(185), normal, overflow},
		{"180 ms above the best", ms(15), ms(195), normal, guarded},
		{"inside the hysteresis band", ms(50), ms(200), guarded, guarded},
		{"below the hysteresis band, still far", ms(50), ms(170), guarded, overflow},
		{"under 3 × the best", ms(50), ms(140), normal, normal},
		{"far, inside the ratio band", ms(50), ms(130), overflow, overflow},
		{"far, below the ratio band", ms(50), ms(110), overflow, normal},
		{"above 500 ms", ms(300), ms(600), normal, guarded},
		{"below 500 ms", ms(400), ms(480), normal, normal},
		{"just above 500 ms", ms(400), ms(510), normal, guarded},
		{"500 ms limit, inside the band", ms(300), ms(450), guarded, guarded},
		{"500 ms limit, below the band", ms(300), ms(390), guarded, normal},
		{"3 × a 100 ms best", ms(100), ms(310), normal, guarded},
		{"under 3 × a 100 ms best", ms(100), ms(290), normal, normal},
		{"all slow, under 3 × the best", ms(700), ms(900), normal, normal},
		{"all slow, above 3 × the best", ms(700), ms(2200), normal, guarded},
		{"all slow, inside the band", ms(700), ms(1700), guarded, guarded},
		{"all slow, below the band", ms(700), ms(1600), guarded, normal},
		{"the best path itself", ms(50), ms(50), guarded, normal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, tt.best, tt.srtt)
			p := te.e.paths[2]
			p.rtt.srtt = tt.srtt
			p.guarded, p.overflowOnly = tt.before == guarded, tt.before == overflow
			te.e.updateGuards()
			got := normal
			switch {
			case p.guarded && p.overflowOnly:
				got = "both"
			case p.guarded:
				got = guarded
			case p.overflowOnly:
				got = overflow
			}
			if got != tt.want {
				t.Errorf("best %v, path %v (%s): %s, want %s", tt.best, tt.srtt, tt.before, got, tt.want)
			}
			if b := te.e.paths[1]; b.guarded || b.overflowOnly {
				t.Error("the best path is guarded or overflow-only")
			}
		})
	}
}

// TestHoldCountsPathsWithNewData: the reorder hold skips a path this engine
// guards, unless it delivered data the reorder buffer had not seen within
// holdDataWindow. The peer guards by its own RTTs (or by an older rule) and
// may send on it; before, every such packet came after the hold.
func TestHoldCountsPathsWithNewData(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	short, long := holdTime(ms(20), ms(20)), holdTime(ms(20), ms(250))
	ip := func(seq uint32) []wire.Frame {
		return []wire.Frame{&wire.IP{Seq: seq, Packet: udpPacket(4000, 4000, 100)}}
	}
	for _, tt := range []struct {
		name  string
		setup func(te *testEngine)
		want  time.Duration
	}{
		{"no data on the guarded path", func(*testEngine) {}, short},
		{"new data on it", func(te *testEngine) { te.e.Receive(2, 200, ip(10)) }, long},
		{"late data on it", func(te *testEngine) {
			te.e.Receive(1, 200, ip(10))
			te.e.Receive(2, 200, ip(9))
		}, long},
		{"only duplicates on it", func(te *testEngine) {
			te.e.Receive(1, 200, ip(10))
			te.e.Receive(2, 200, ip(10))
		}, short},
		{"new data on it longer ago than holdDataWindow", func(te *testEngine) {
			te.e.Receive(2, 200, ip(10))
			te.now = te.now.Add(holdDataWindow + time.Millisecond)
		}, short},
	} {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, ms(20), ms(250))
			te.e.cfg.Deliver = func([]byte) {}
			te.e.Tick()
			if !te.e.paths[2].guarded {
				t.Fatal("250 ms path next to a 20 ms one not guarded")
			}
			tt.setup(te)
			if got := te.e.holdTime(te.now); got != tt.want {
				t.Errorf("hold %v, want %v", got, tt.want)
			}
		})
	}
}

// TestGuardsByClass: only a path that can take the overflow (the class in
// use, or a secondary path next to normal ones) is overflow-only when far
// from the best path; a far path of a lower class stays guarded, out of the
// reorder hold. With no normal path up, a far secondary or backup path takes
// only the overflow of its class: before, pick gave it every packet.
func TestGuardsByClass(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	const best, far = 20, 120 // 120 ms: far (> 3 × 20 ms), under the 195 ms guard margin
	for _, tt := range []struct {
		name        string
		bestCls     Priority
		farCls      Priority
		wantGuarded bool
		wantOver    bool
	}{
		{"normal next to normal", Normal, Normal, false, true},
		{"secondary next to normal", Normal, Secondary, false, true},
		{"backup next to normal", Normal, Backup, true, false},
		{"secondary next to secondary", Secondary, Secondary, false, true},
		{"backup next to secondary", Secondary, Backup, true, false},
		{"backup next to backup", Backup, Backup, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, ms(best), ms(far))
			te.e.SetPathConfig(1, PathConfig{Priority: tt.bestCls})
			te.e.SetPathConfig(2, PathConfig{Priority: tt.farCls})
			te.e.updateGuards()
			p := te.e.paths[2]
			if p.guarded != tt.wantGuarded || p.overflowOnly != tt.wantOver {
				t.Fatalf("guarded %v overflow-only %v, want %v %v", p.guarded, p.overflowOnly, tt.wantGuarded, tt.wantOver)
			}
			// The near path has room: pick never chooses the far one.
			for range 3 {
				if got := te.e.pick(te.now, 1200, nil, 0, false); got != te.e.paths[1] {
					t.Fatalf("pick chose path %v, want the near path 1", got.id)
				}
			}
			if got := te.e.reliableFit(); got != te.e.paths[1].maxDatagram() {
				t.Errorf("reliableFit %d, want the near path's %d", got, te.e.paths[1].maxDatagram())
			}
			hold, short := te.e.holdTime(te.now), holdTime(ms(best), ms(best))
			if tt.wantGuarded && hold != short {
				t.Errorf("guarded far path in the hold: %v, want %v", hold, short)
			}
			if tt.wantOver && hold == short {
				t.Errorf("overflow-only far path left out of the hold (%v)", hold)
			}
		})
	}
}

// TestSplitOverflow: a fallback tier keeps its overflow-only paths for the
// overflow; with only overflow-only paths left, they take every packet.
func TestSplitOverflow(t *testing.T) {
	near, far1, far2 := &path{id: 1}, &path{id: 2, overflowOnly: true}, &path{id: 3, overflowOnly: true}
	for _, tt := range []struct {
		name            string
		in              []*path
		first, overflow []*path
	}{
		{"near and far", []*path{far1, near, far2}, []*path{near}, []*path{far1, far2}},
		{"only near", []*path{near}, []*path{near}, nil},
		{"only far", []*path{far1, far2}, []*path{far1, far2}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			first, overflow := splitOverflow(tt.in)
			if !slices.Equal(first, tt.first) || !slices.Equal(overflow, tt.overflow) {
				t.Errorf("first %v overflow %v, want %v %v", ids(first), ids(overflow), ids(tt.first), ids(tt.overflow))
			}
		})
	}
}

func ids(ps []*path) []uint8 {
	var out []uint8
	for _, p := range ps {
		out = append(out, p.id)
	}
	return out
}
