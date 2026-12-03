package bond

import (
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// smallIPFrames counts the IP frames of fewer than 1000 bytes sent on any path.
func (te *testEngine) smallIPFrames() int {
	n := 0
	for _, ds := range te.sent {
		for _, d := range ds {
			for _, f := range d {
				if ip, ok := f.(*wire.IP); ok && len(ip.Packet) < 1000 {
					n++
				}
			}
		}
	}
	return n
}

// A reliable payload no path can carry (chunked while a bigger path was
// alive) must not stop the IP queue: flush left its loop when the reliable
// head found no path, and with the reliable queue's turn the IP queue was
// never served or drained again.
func TestReliableHeadWithoutPathKeepsIPMoving(t *testing.T) {
	tests := []struct {
		name    string
		relSize int
		wantRel int // reliable bytes still queued
	}{
		{"reliable fits", 1000, 0},
		{"reliable fits no path", DefaultTunnelMTU, DefaultTunnelMTU},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 50*time.Millisecond)
			te.e.SetAggregation(false)
			te.e.paths[1].mtu = MinPathMTU
			rel := make([]byte, tt.relSize)
			rel[0] = 0x20 // a stream frame type
			if _, err := te.e.SendReliable(rel); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				te.send(tcpPacket(500, 0x10))
			}
			for range 10 {
				te.now = te.now.Add(5 * time.Millisecond)
				te.e.Tick()
			}
			st := te.e.Stats()
			if got := te.smallIPFrames(); got != 5 {
				t.Errorf("%d of 5 IP packets sent, want all", got)
			}
			if st.Dropped != 0 || st.Reliable != tt.wantRel {
				t.Errorf("dropped %d, reliable backlog %d; want 0, %d", st.Dropped, st.Reliable, tt.wantRel)
			}
		})
	}
}

// An IP packet that no live path can carry is dropped at once instead of
// holding the queue behind it for maxWait (1.5 × RTT, ≥ 100 ms) — unless a
// live path is not probed yet (its MTU may still turn out big enough).
func TestOversizeIPHeadDropped(t *testing.T) {
	bulk := func() []byte { return tcpPacket(1300-40, 0x10) }
	dns := func() []byte { return udpPacket(53, 40000, 1300-28) }
	tests := []struct {
		name        string
		mtus        []int // per path, 0 = not probed
		dead2       bool  // path 2 DEAD
		big         func() []byte
		small       func() []byte
		wantDropped uint64
		wantSmall   int // small packets sent before maxWait
	}{
		{"fits no path", []int{MinPathMTU}, false, bulk, func() []byte { return tcpPacket(500, 0x10) }, 1, 2},
		{"critical fits no path", []int{MinPathMTU}, false, dns, func() []byte { return udpPacket(53, 40001, 100) }, 1, 2},
		{"bigger path", []int{MinPathMTU, 1452}, false, bulk, func() []byte { return tcpPacket(500, 0x10) }, 0, 2},
		{"bigger path dead", []int{MinPathMTU, 1452}, true, bulk, func() []byte { return tcpPacket(500, 0x10) }, 1, 2},
		{"unprobed path", []int{MinPathMTU, 0}, false, bulk, func() []byte { return tcpPacket(500, 0x10) }, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rtts := make([]time.Duration, len(tt.mtus))
			for i := range rtts {
				rtts[i] = 5 * time.Millisecond
			}
			te := newTestEngine(t, rtts...)
			te.e.SetAggregation(false)
			te.e.SetRedundancy(RedundancyOff)
			for i, m := range tt.mtus {
				te.e.paths[uint8(i+1)].mtu = m
			}
			if tt.dead2 {
				te.e.paths[2].state = Dead
			}
			te.e.Send(tt.big())
			te.e.Send(tt.small())
			te.e.Send(tt.small())
			for range 5 {
				te.now = te.now.Add(5 * time.Millisecond)
				te.e.Tick()
			}
			if got := te.e.Stats().Dropped; got != tt.wantDropped {
				t.Errorf("dropped %d, want %d", got, tt.wantDropped)
			}
			if got := te.smallIPFrames(); got < tt.wantSmall || (tt.wantSmall == 0 && got != 0) {
				t.Errorf("%d small packets sent within 25 ms, want %d", got, tt.wantSmall)
			}
		})
	}
}
