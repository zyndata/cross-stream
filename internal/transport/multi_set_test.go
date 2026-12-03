package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// pipeDialer dials connection set members over net.Pipe; remotes gets the
// far end of each in dial order. Dials after the first ready ones report on
// entered and wait for their result on release (nil: a new connection) or
// for the set's end.
type pipeDialer struct {
	ready   int
	n       atomic.Int32
	remotes chan net.Conn
	entered chan struct{}
	release chan error
}

func newPipeDialer(ready int) *pipeDialer {
	return &pipeDialer{ready: ready, remotes: make(chan net.Conn, 16),
		entered: make(chan struct{}, 16), release: make(chan error)}
}

func (p *pipeDialer) dial(ctx context.Context) (*tcpConn, error) {
	if int(p.n.Add(1)) > p.ready {
		p.entered <- struct{}{}
		select {
		case err := <-p.release:
			if err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	local, remote := net.Pipe()
	p.remotes <- remote
	return newTCPConn(local), nil
}

// TestConnSetRecvAllocs: a packet received on a connection set costs about
// its own size in allocations. Before, each one took a fresh zeroed 64 KiB
// buffer (65.4 KB per 1400-byte packet, ~5× the CPU of an exact copy).
func TestConnSetRecvAllocs(t *testing.T) {
	tests := []struct {
		name string
		size int
	}{
		{"ack", 60},
		{"full-size datagram", 1400},
		{"large", 9000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pd := newPipeDialer(1)
			s, err := dialSet(context.Background(), 1, pd.dial)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			remote := <-pd.remotes
			const pkts = 2000
			frame := make([]byte, 2+tc.size)
			binary.BigEndian.PutUint16(frame, uint16(tc.size))
			buf := make([]byte, MaxPacket)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			go func() {
				for range pkts {
					if _, err := remote.Write(frame); err != nil {
						return
					}
				}
			}()
			for range pkts {
				if n, err := s.Recv(buf); err != nil || n != tc.size {
					t.Fatalf("recv %d %v", n, err)
				}
			}
			runtime.ReadMemStats(&after)
			per := int((after.TotalAlloc - before.TotalAlloc) / pkts)
			if limit := tc.size + 4<<10; per > limit {
				t.Fatalf("%d bytes allocated per %d-byte packet, want ≤ %d", per, tc.size, limit)
			}
		})
	}
}

// TestConnSetLastConnDies: a set whose last connection dies ends at once
// unless a replacement dial is in flight. Before, it also waited for a
// filler asleep in backoff (up to 30 s): Send gave ErrQueueFull, Recv
// blocked and neither the relay nor the hub redialed the path.
func TestConnSetLastConnDies(t *testing.T) {
	refused := errors.New("dial refused")
	tests := []struct {
		name    string
		stable  bool  // members lived ≥ memberStable: the replacement is dialed at once
		dial    error // that dial's result (nil: a new connection)
		wantErr bool
	}{
		{"filler asleep in backoff", false, nil, true},
		{"dial in flight succeeds", true, nil, false},
		{"dial in flight fails", true, refused, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pd := newPipeDialer(2)
			s, err := dialSet(context.Background(), 2, pd.dial)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			waitConns(t, s, 2)
			r0, r1 := <-pd.remotes, <-pd.remotes
			s.mu.Lock()
			if tc.stable {
				for _, m := range s.members {
					m.born = time.Now().Add(-2 * memberStable)
				}
			} else {
				s.backoff = 4 * time.Second // the next young death makes it 8 s
			}
			s.mu.Unlock()
			_ = r0.Close()
			waitConns(t, s, 1)
			if tc.stable {
				<-pd.entered // the replacement dial is in flight
			}
			_ = r1.Close()
			waitConns(t, s, 0)
			got := make(chan error, 1)
			go func() {
				_, err := s.Recv(make([]byte, MaxPacket))
				got <- err
			}()
			if tc.stable {
				select {
				case err := <-got:
					t.Fatalf("set ended while a dial was in flight: %v", err)
				case <-time.After(200 * time.Millisecond):
				}
				pd.release <- tc.dial
				if tc.dial == nil {
					r := <-pd.remotes
					go func() { _, _ = r.Write([]byte{0, 1, 7}) }()
				}
			}
			select {
			case err := <-got:
				if (err != nil) != tc.wantErr {
					t.Fatalf("Recv error %v, want error %v", err, tc.wantErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Recv still blocked with no connection left")
			}
		})
	}
}
