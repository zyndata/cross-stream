package session

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/zyndata/cross-stream/internal/crypto"
	"github.com/zyndata/cross-stream/internal/wire"
)

// counterSink is a Sender that keeps only the packets whose send index is
// in keep (the hub's counter of its first keys equals that index).
type counterSink struct {
	n    int
	keep map[int][]byte
}

func (c *counterSink) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) {
	if _, ok := c.keep[c.n]; ok {
		c.keep[c.n] = append([]byte(nil), b...)
	}
	c.n++
	return len(b), nil
}

// TestOpenLateStreamBacklog: one counter is shared by all paths, so a
// TCP/WSS path's backlog released after a stall lands far behind the
// counters the other paths delivered meanwhile. Packets inside the replay
// window open (8192 behind was refused before the window grew); packets
// below it are refused and counted as too old, apart from authentication
// failures and duplicates.
func TestOpenLateStreamBacklog(t *testing.T) {
	const top = crypto.ReplayWindowSize + 10
	tests := []struct {
		name    string
		counter int
		tamper  bool
		want    error // nil, ErrTooOld or ErrAuth (not ErrTooOld)
	}{
		{"newest", top, false, nil},
		{"8192 behind", top - 8192, false, nil},
		{"9000 behind", top - 9000, false, nil},
		{"edge of the window", top - crypto.ReplayWindowSize, false, ErrTooOld},
		{"far behind", 1, false, ErrTooOld},
		{"just inside", top - crypto.ReplayWindowSize + 1, false, nil},
		{"duplicate", top - 9000, false, ErrAuth},
		{"forged", top - 1, true, ErrAuth},
	}
	keep := map[int][]byte{}
	for _, tt := range tests {
		keep[tt.counter] = nil
	}
	p := newPair(t)
	sink := &counterSink{keep: keep}
	p.hub.SetPath(1, srvAddr, sink)
	for i := 0; i <= top; i++ {
		if err := p.hub.SendOn(1, &wire.Ping{TS: uint64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	var tooOld, rejected uint64
	for _, tt := range tests {
		pkt := append([]byte(nil), keep[tt.counter]...)
		if tt.tamper {
			pkt[len(pkt)-1] ^= 1
		}
		_, err := deliver(p.srv, pkt, hubAddr, p.srvOut)
		switch {
		case tt.want == nil && err != nil:
			t.Errorf("%s (counter %d): %v", tt.name, tt.counter, err)
		case tt.want != nil && !errors.Is(err, tt.want):
			t.Errorf("%s (counter %d): err %v, want %v", tt.name, tt.counter, err, tt.want)
		case errors.Is(tt.want, ErrTooOld):
			tooOld++
		case tt.want != nil && errors.Is(err, ErrTooOld):
			t.Errorf("%s (counter %d): counted as too old", tt.name, tt.counter)
		case tt.want != nil:
			rejected++
		}
	}
	st := p.srv.Stats()
	if st.TooOld != tooOld || st.Rejected != rejected {
		t.Fatalf("stats too old %d rejected %d, want %d and %d", st.TooOld, st.Rejected, tooOld, rejected)
	}
	if !errors.Is(ErrTooOld, ErrAuth) {
		t.Fatal("ErrTooOld must wrap ErrAuth (callers treat both as a refused packet)")
	}
}

// TestOpenTooOldAfterRekey: within OldKeyLifetime after a rekey, a late
// packet of the old keys below their window counts as too old, while a
// repeat of a new-keys counter (far below the old keys' window) is a
// duplicate.
func TestOpenTooOldAfterRekey(t *testing.T) {
	p := newPair(t)
	for i := range 6 { // counters 0-5 of the old keys; 5 arrives late
		if err := p.hub.SendOn(0, &wire.Ping{TS: uint64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	late, _ := p.hubOut.last(t)
	late = append([]byte(nil), late...)
	const newest = crypto.ReplayWindowSize - 1 // sink index of counter ReplayWindowSize+5
	sink := &counterSink{keep: map[int][]byte{newest: nil}}
	p.hub.SetPath(1, srvAddr, sink)
	for range crypto.ReplayWindowSize {
		if err := p.hub.SendOn(1, &wire.Ping{TS: 6}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := deliver(p.srv, sink.keep[newest], hubAddr, p.srvOut); err != nil {
		t.Fatal(err)
	}
	p.handshake(t)
	if err := p.hub.SendOn(0, &wire.Ping{TS: 4}); err != nil { // counter 0, new keys
		t.Fatal(err)
	}
	fresh, _ := p.hubOut.last(t)
	fresh = append([]byte(nil), fresh...)
	if _, err := deliver(p.srv, fresh, hubAddr, p.srvOut); err != nil {
		t.Fatal(err)
	}
	if _, err := deliver(p.srv, late, hubAddr, p.srvOut); !errors.Is(err, ErrTooOld) {
		t.Fatalf("late packet of the old keys: %v, want ErrTooOld", err)
	}
	if _, err := deliver(p.srv, fresh, hubAddr, p.srvOut); err == nil || errors.Is(err, ErrTooOld) {
		t.Fatalf("repeated packet of the new keys: %v, want a duplicate", err)
	}
	if st := p.srv.Stats(); st.TooOld != 1 || st.Rejected != 1 {
		t.Fatalf("stats too old %d rejected %d, want 1 and 1", st.TooOld, st.Rejected)
	}
}
