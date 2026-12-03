package pep

import (
	"context"
	"io"
	"net"
	"testing"
)

func TestWinGrowsWithBytesRead(t *testing.T) {
	tests := []struct {
		name    string
		window  int
		readOff uint64
		want    uint64
	}{
		{"new stream", DefaultWindow, 0, InitWindow},
		{"small read keeps the initial window", DefaultWindow, 100 << 10, InitWindow},
		{"twice the bytes read", DefaultWindow, 1 << 20, 2 << 20},
		{"capped at Window", DefaultWindow, 3 << 20, DefaultWindow},
		{"Window below InitWindow", 64 << 10, 0, 64 << 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Session{cfg: Config{Window: tt.window}}
			if got := s.winLocked(&Stream{readOff: tt.readOff}); got != tt.want {
				t.Errorf("window %d, want %d", got, tt.want)
			}
		})
	}
}

// Idle streams used to hold a full 4 MB grant each, so after 64 of them the
// 256 MB cap was used up and a new bulk stream ran on the 64 KiB floor.
func TestIdleStreamsLeaveRoomForBulk(t *testing.T) {
	const bulk = 8 << 20
	tests := []struct {
		name string
		idle int
	}{
		{"alone", 0},
		{"after 80 idle streams", 80},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			quiet := origin(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
			loud := origin(t, func(c net.Conn) { _, _ = c.Write(make([]byte, bulk)) })
			p := newPair(t, Config{Dial: tcpDial}, Config{}, 4, 0)
			for range tt.idle {
				if _, err := p.hub.Open(context.Background(), quiet); err != nil {
					t.Fatal(err)
				}
			}
			if g, limit := p.hub.Stats().Granted, tt.idle*InitWindow; g > limit {
				t.Errorf("%d idle streams hold %d bytes of credit, want at most %d", tt.idle, g, limit)
			}
			st, err := p.hub.Open(context.Background(), loud)
			if err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 32<<10)
			n, maxCredit := 0, uint64(0)
			for {
				k, err := st.Read(buf)
				n += k
				p.hub.mu.Lock()
				maxCredit = max(maxCredit, st.rcvMax-st.readOff)
				p.hub.mu.Unlock()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("read after %d bytes: %v", n, err)
				}
			}
			if n != bulk {
				t.Fatalf("read %d bytes, want %d", n, bulk)
			}
			if maxCredit < DefaultWindow/2 {
				t.Errorf("bulk stream credit peaked at %d bytes, want at least %d", maxCredit, DefaultWindow/2)
			}
		})
	}
}
