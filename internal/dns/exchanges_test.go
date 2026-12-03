package dns

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func TestExchanges(t *testing.T) {
	msg := func(id uint16, answer bool) []byte {
		b := make([]byte, headerLen)
		binary.BigEndian.PutUint16(b, id)
		if answer {
			binary.BigEndian.PutUint16(b[2:], flagQR|flagRA)
		}
		return b
	}
	q := func(id uint16) []byte { return msg(id, false) }
	a := func(id uint16) []byte { return msg(id, true) }
	type step struct {
		query bool
		b     []byte
		done  bool // Answer's result
	}
	many := make([]step, 0, maxPending+2)
	for i := range maxPending + 1 {
		many = append(many, step{true, q(uint16(i)), false})
	}
	many = append(many, step{false, a(0), false})
	tests := []struct {
		name  string
		steps []step
	}{
		{"one query, one answer", []step{{true, q(1), false}, {false, a(1), true}}},
		{"parallel A and AAAA", []step{{true, q(1), false}, {true, q(2), false}, {false, a(2), false}, {false, a(1), true}}},
		{"retry with the same id", []step{{true, q(1), false}, {true, q(1), false}, {false, a(1), true}}},
		{"answer for another id", []step{{true, q(1), false}, {false, a(9), false}, {false, a(1), true}}},
		{"repeated answer", []step{{true, q(1), false}, {false, a(1), true}, {false, a(1), false}}},
		{"sequential reuse", []step{{true, q(1), false}, {false, a(1), true}, {true, q(2), false}, {false, a(2), true}}},
		{"not a query: never done", []step{{true, a(1), false}, {false, a(1), false}}},
		{"short datagram: never done", []step{{true, []byte{1, 2, 3}, false}, {false, a(1), false}}},
		{"not an answer: never done", []step{{true, q(1), false}, {false, q(1), false}, {false, a(1), false}}},
		{"too many queries in flight", many},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var x Exchanges
			for i, s := range tt.steps {
				if s.query {
					x.Query(s.b)
					continue
				}
				if got := x.Answer(s.b); got != s.done {
					t.Fatalf("step %d: Answer = %v, want %v", i, got, s.done)
				}
			}
		})
	}
}

// The DIRECT flow ending (Exchanges) relies on the forwarder asking every
// upstream query from a new socket with a random id: one query, one flow,
// and a random source port against spoofed answers.
func TestForwarderQueryPerSocket(t *testing.T) {
	up := newUpstream(t, func(q []byte, _ bool) []byte { return buildAnswer(q, rcodeOK, 300, 1, 0) })
	var mu sync.Mutex
	ports := map[string]bool{}
	ids := map[uint16]bool{}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		ports[c.LocalAddr().String()] = true
		mu.Unlock()
		return idConn{c, func(id uint16) { mu.Lock(); ids[id] = true; mu.Unlock() }}, nil
	}
	s := New(Config{Upstreams: []netip.AddrPort{up.addr}, Dial: dial, Timeout: 300 * time.Millisecond,
		Log: slog.New(slog.DiscardHandler)})
	const n = 20
	for i := range n {
		if r := s.Answer(context.Background(), buildQuery(7, fmt.Sprintf("host%d.example", i), 0), false); r == nil {
			t.Fatalf("query %d: no answer", i)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ports) != n || up.udpN.Load() != n {
		t.Fatalf("%d upstream queries from %d sockets, want %d from %d", up.udpN.Load(), len(ports), n, n)
	}
	if len(ids) < n-2 { // random ids; the client's id was 7 every time
		t.Errorf("%d distinct upstream ids for %d queries", len(ids), n)
	}
}

// idConn reports the DNS id of every message written.
type idConn struct {
	net.Conn
	id func(uint16)
}

func (c idConn) Write(b []byte) (int, error) {
	if len(b) >= 2 {
		c.id(binary.BigEndian.Uint16(b))
	}
	return c.Conn.Write(b)
}
