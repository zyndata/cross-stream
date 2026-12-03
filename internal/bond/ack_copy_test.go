package bond

import (
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// TestAckCopyPaths: every ACK goes on the best path (lowest RTT) and a copy
// on the second one only when that is an ALIVE normal path: never on a
// secondary, backup, sleeping, capped or off path (battery, data caps).
func TestAckCopyPaths(t *testing.T) {
	tests := []struct {
		name  string
		setup func(e *Engine, p *path)
		copy  bool
	}{
		{"alive normal", func(*Engine, *path) {}, true},
		{"secondary", func(e *Engine, _ *path) { e.SetPathConfig(2, PathConfig{Priority: Secondary}) }, false},
		{"backup alive", func(e *Engine, _ *path) { e.SetPathConfig(2, PathConfig{Priority: Backup}) }, false},
		{"backup sleeping", func(e *Engine, p *path) {
			e.SetPathConfig(2, PathConfig{Priority: Backup})
			e.setState(p, Sleeping, t0)
		}, false},
		{"backup only from this side", func(e *Engine, _ *path) { e.SetPathConfig(2, PathConfig{Dir: DirBackupOnly}) }, false},
		{"off from this side", func(e *Engine, _ *path) { e.SetPathConfig(2, PathConfig{Dir: DirOff}) }, false},
		{"capped", func(e *Engine, _ *path) {
			e.SetPathConfig(2, PathConfig{CapBytes: 1000})
			e.SetUsed(2, 1000)
		}, false},
		{"suspect", func(e *Engine, p *path) { e.setState(p, Suspect, t0) }, false},
		{"dead", func(e *Engine, _ *path) { e.MarkDead(2) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 30*time.Millisecond, 40*time.Millisecond)
			te.e.cfg.Deliver = func([]byte) {}
			tt.setup(te.e, te.e.paths[2])
			for _, id := range []uint8{1, 2} {
				te.e.paths[id].lastRecv = te.now
			}
			clear(te.sent)
			for seq := range uint32(AckEvery) { // AckEvery packets: ACK due at once
				te.e.Receive(1, 100, []wire.Frame{&wire.IP{Seq: seq, Packet: tcpPacket(40, 0x10)}})
			}
			acks := func(id uint8) int {
				n := 0
				for _, d := range te.sent[id] {
					for _, f := range d {
						if _, ok := f.(*wire.Ack); ok {
							n++
						}
					}
				}
				return n
			}
			if acks(1) == 0 {
				t.Fatal("no ACK on the best path")
			}
			if got := acks(2) > 0; got != tt.copy {
				t.Errorf("ACK copy on path 2: %v, want %v (best path: %d ACK frames)", got, tt.copy, acks(1))
			}
		})
	}
}

// TestSimAckReverseStall: 4 TCP flows a → b over two 20 Mb/s paths (30 and
// 40 ms). Only the ACK direction (b → a) of path 1, the ACK path, stalls
// for up to 250 / 400 ms every 1–3 s. With every ACK on path 1, healthy
// path 2 declared its whole flight lost and turned SUSPECT at each stall
// (1935 / 2302 packets lost, 0 / 4 times SUSPECT, 33.7 / 33.8 Mb/s against
// 36.8 without stalls); the copy on path 2 keeps its ACKs coming (0 lost,
// 36.7 / 36.6 Mb/s).
func TestSimAckReverseStall(t *testing.T) {
	for _, stall := range []time.Duration{250 * time.Millisecond, 400 * time.Millisecond} {
		t.Run(stall.String(), func(t *testing.T) {
			s := newSim(t, []linkSpec{
				{mbps: 20, rtt: 30 * time.Millisecond},
				{mbps: 20, rtt: 40 * time.Millisecond},
			})
			s.b.out[1].stall = stall
			s.run(time.Second)
			fs := s.tcpFlows(4)
			s.run(5 * time.Second)
			at, b := s.now, tcpBytes(fs)
			s.run(20 * time.Second)
			got := float64(tcpBytes(fs)-b) * 8 / s.now.Sub(at).Seconds() / 1e6
			p2 := s.pathStats(s.a, 2)
			suspect := 0
			for _, st := range s.a.states[2] {
				if st == Suspect {
					suspect++
				}
			}
			t.Logf("goodput %.2f Mb/s, path 2 lost %d, suspect %d times", got, p2.Lost, suspect)
			logPaths(s, fs)
			if p2.Lost > 100 || suspect > 0 {
				t.Errorf("healthy path 2: %d packets lost, SUSPECT %d times, want ~0 and never", p2.Lost, suspect)
			}
			if got < 35 {
				t.Errorf("goodput %.2f Mb/s, want ≥ 35 (36.8 without stalls)", got)
			}
		})
	}
}

// TestAckCopyTarget: with three paths the copy goes to the best ALIVE normal
// path other than the ACK path, not to whatever ranks second: an ALIVE
// secondary path with a lower RTT took that slot and left the normal path
// tied to the ACK path's return direction. A stale ACK path still copies
// to the second best, whatever it is.
func TestAckCopyTarget(t *testing.T) {
	tests := []struct {
		name  string
		prio  [3]Priority
		setup func(e *Engine)
		want  [3]bool // ACKs on paths 1, 2, 3 (30, 35, 60 ms)
		on    uint8   // path the data arrives on
	}{
		{"normal, secondary, normal", [3]Priority{Normal, Secondary, Normal}, nil, [3]bool{true, false, true}, 1},
		{"normal, normal, normal", [3]Priority{Normal, Normal, Normal}, nil, [3]bool{true, true, false}, 1},
		{"secondary best", [3]Priority{Secondary, Normal, Normal}, nil, [3]bool{true, true, false}, 1},
		{"normal, secondary, backup", [3]Priority{Normal, Secondary, Backup}, nil, [3]bool{true, false, false}, 1},
		{"normal, capped, normal", [3]Priority{Normal, Normal, Normal}, func(e *Engine) {
			e.SetPathConfig(2, PathConfig{CapBytes: 1000})
			e.SetUsed(2, 1000)
		}, [3]bool{true, false, true}, 1},
		{"normal, suspect, normal", [3]Priority{Normal, Normal, Normal}, func(e *Engine) {
			e.setState(e.paths[2], Suspect, t0)
		}, [3]bool{true, false, true}, 1},
		{"stale best copies to second", [3]Priority{Normal, Secondary, Normal}, func(e *Engine) {
			e.paths[1].lastRecv = t0.Add(-2 * ackStale)
		}, [3]bool{true, true, false}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 30*time.Millisecond, 35*time.Millisecond, 60*time.Millisecond)
			te.e.cfg.Deliver = func([]byte) {}
			for i, prio := range tt.prio {
				te.e.SetPathConfig(uint8(i+1), PathConfig{Priority: prio})
				te.e.paths[uint8(i+1)].lastRecv = te.now
			}
			if tt.setup != nil {
				tt.setup(te.e)
			}
			clear(te.sent)
			for seq := range uint32(AckEvery) { // AckEvery packets: ACK due at once
				te.e.Receive(tt.on, 100, []wire.Frame{&wire.IP{Seq: seq, Packet: tcpPacket(40, 0x10)}})
			}
			var got [3]bool
			for i := range got {
				for _, d := range te.sent[uint8(i+1)] {
					for _, f := range d {
						if _, ok := f.(*wire.Ack); ok {
							got[i] = true
						}
					}
				}
			}
			if got != tt.want {
				t.Errorf("ACKs on paths 1-3: %v, want %v", got, tt.want)
			}
		})
	}
}
