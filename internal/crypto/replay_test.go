package crypto

import (
	"math/rand/v2"
	"testing"
)

func TestReplayWindowSequence(t *testing.T) {
	tests := []struct {
		name string
		seq  []uint64
		want []bool
	}{
		{"in order", []uint64{0, 1, 2, 3}, []bool{true, true, true, true}},
		{"duplicate zero", []uint64{0, 0}, []bool{true, false}},
		{"duplicate", []uint64{5, 6, 5, 6}, []bool{true, true, false, false}},
		{"out of order", []uint64{10, 3, 7, 1, 3}, []bool{true, true, true, true, false}},
		{"edge of window", []uint64{ReplayWindowSize, 1, 0}, []bool{true, true, false}},
		{"too old", []uint64{3 * ReplayWindowSize, 2 * ReplayWindowSize, 2*ReplayWindowSize + 1}, []bool{true, false, true}},
		// 8192 behind (the old window size): about 1 s at 80-100 Mb/s, a
		// TCP path's backlog after one retransmission timeout.
		{"8192 behind", []uint64{100000, 100000 - 8192, 100000 - 8193}, []bool{true, true, true}},
		// About 5 s at 100 Mb/s of 1400-byte packets (~8900 packets/s).
		{"5 s at 100 Mb/s", []uint64{200000, 200000 - 5*8900}, []bool{true, true}},
		{"late then replayed", []uint64{200000, 200000 - 60000, 200000 - 60000}, []bool{true, true, false}},
		{"window slides past a late one", []uint64{100, 100 + ReplayWindowSize - 1, 101, 100 + ReplayWindowSize + 1, 101, 102},
			[]bool{true, true, true, true, false, true}},
		{"big jump clears ring", []uint64{1, 1000000, 1, 1000000 - 1, 1000000}, []bool{true, true, false, true, false}},
		{"jump exactly ring size", []uint64{64, 64 + ringBlocks*blockBits, 64 + ringBlocks*blockBits - 1}, []bool{true, true, true}},
		{"reserved counter", []uint64{MaxCounter + 1}, []bool{false}},
		{"max counter", []uint64{MaxCounter, MaxCounter, MaxCounter - 1}, []bool{true, false, true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var w ReplayWindow
			for i, n := range tt.seq {
				if got := w.Update(n); got != tt.want[i] {
					t.Fatalf("step %d counter %d: got %v want %v", i, n, got, tt.want[i])
				}
			}
		})
	}
}

// The ring must hold the whole window plus the partly used block at each
// end, or a counter would alias one still inside the window.
func TestReplayWindowRingCoversWindow(t *testing.T) {
	if ringBlocks*blockBits < ReplayWindowSize+2*blockBits {
		t.Fatalf("ring of %d bits for a window of %d", ringBlocks*blockBits, ReplayWindowSize)
	}
}

func TestReplayWindowCheckDoesNotRecord(t *testing.T) {
	var w ReplayWindow
	for range 2 {
		if !w.Check(5) {
			t.Fatal("check must not record")
		}
	}
	w.Update(5)
	if w.Check(5) {
		t.Fatal("check after update accepted a duplicate")
	}
}

// Compares the bitmap against a map-based model under heavy reordering.
func TestReplayWindowModel(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var w ReplayWindow
	seen := map[uint64]bool{}
	var highest uint64
	base := uint64(0)
	for i := range 200000 {
		base += uint64(rng.IntN(4))
		n := base + uint64(rng.IntN(3*ReplayWindowSize))
		if n >= 3*ReplayWindowSize/2 {
			n -= uint64(rng.IntN(3 * ReplayWindowSize / 2))
		}
		want := !seen[n] && (n > highest || highest-n < ReplayWindowSize)
		if i == 0 {
			want = true
		}
		if got := w.Update(n); got != want {
			t.Fatalf("step %d counter %d highest %d: got %v want %v", i, n, highest, got, want)
		}
		if want {
			seen[n] = true
			if n > highest {
				highest = n
			}
		}
	}
}

func TestReplayWindowTooOld(t *testing.T) {
	const top = 3 * ReplayWindowSize
	tests := []struct {
		name    string
		counter uint64
		want    bool
	}{
		{"newer", top + 1, false},
		{"highest (duplicate)", top, false},
		{"inside the window", top - ReplayWindowSize + 1, false},
		{"8192 behind", top - 8192, false},
		{"edge of the window", top - ReplayWindowSize, true},
		{"far behind", 0, true},
		{"reserved counter", MaxCounter + 1, false},
	}
	var w ReplayWindow
	w.Update(top)
	for _, tt := range tests {
		if got := w.TooOld(tt.counter); got != tt.want {
			t.Errorf("%s: TooOld(%d) = %v, want %v", tt.name, tt.counter, got, tt.want)
		}
		if w.TooOld(tt.counter) && w.Check(tt.counter) {
			t.Errorf("%s: too old but accepted", tt.name)
		}
	}
	var empty ReplayWindow
	if empty.TooOld(0) {
		t.Error("empty window: counter 0 too old")
	}
}

func TestReplayWindowNewer(t *testing.T) {
	var w ReplayWindow
	if !w.Newer(0) {
		t.Error("counter 0 is newer than an empty window")
	}
	w.Update(0)
	if w.Newer(0) || !w.Newer(1) {
		t.Error("after 0: want 0 not newer, 1 newer")
	}
	w.Update(10)
	if w.Newer(5) || w.Newer(10) || !w.Newer(11) {
		t.Error("after 10: want 5 and 10 not newer, 11 newer")
	}
}
