package pep

import (
	"bytes"
	"net/netip"
	"testing"
	"time"
)

// The bond re-chunks a reliable payload that no path can carry any more
// (decisions.md [fix 2026-12-03]): its STREAM_DATA arrives as smaller pieces
// at the same offsets, and the original copy may arrive too, in any order.
// The receiver must put the same bytes together whatever arrives.
func TestReceiverTakesRechunkedData(t *testing.T) {
	data := make([]byte, 2690)
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	type piece struct{ from, to int }
	pieces := map[string]piece{
		"A": {0, 1345}, "B": {1345, 2690}, // as the PEP cut them
		"B1": {1345, 2517}, "B2": {2517, 2690}, // B re-chunked for a 1224 path
		"B1a": {1345, 1900}, "B1b": {1900, 2517}, // B1 re-chunked again
	}
	tests := []struct {
		name  string
		order []string
	}{
		{"pieces in order", []string{"A", "B1", "B2"}},
		{"pieces reversed", []string{"B2", "B1", "A"}},
		{"original first", []string{"B", "B1", "B2", "A"}},
		{"original between pieces", []string{"B1", "B", "A", "B2"}},
		{"original after the tail piece", []string{"B2", "B", "A", "B1"}},
		{"only the original of B", []string{"A", "B2", "B"}},
		{"two generations", []string{"B1b", "B2", "B1", "A", "B1a"}},
		{"two generations, original last", []string{"B1a", "A", "B2", "B1b", "B"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Session{cfg: Config{Link: newFakeLink(0, 0, 1), Now: time.Now}, streams: map[uint32]*Stream{}, tombs: map[uint32]time.Time{}}
			st := newStream(s, 1, netip.AddrPort{}, false)
			s.streams[1] = st
			st.rcvMax = 1 << 20
			s.mu.Lock()
			for _, name := range tt.order {
				p := pieces[name]
				s.onData(st, uint64(p.from), data[p.from:p.to])
			}
			s.onClose(st, uint64(len(data)))
			finished, got := st.finished, append([]byte(nil), st.rbuf...)
			s.mu.Unlock()
			if finished {
				t.Fatalf("stream reset: %v", st.endErr)
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("got %d bytes in order, want %d (first difference at %d)", len(got), len(data), firstDiff(got, data))
			}
		})
	}
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}
