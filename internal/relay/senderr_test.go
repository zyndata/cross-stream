package relay

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/control"
	"github.com/zyndata/cross-stream/internal/crypto"
	"github.com/zyndata/cross-stream/internal/wire"
)

// failConn is a server connection whose sends fail with err and which
// receives pkts, then reports closed.
type failConn struct {
	err   error
	pkts  chan []byte
	sends atomic.Int32
}

func (c *failConn) Send([]byte) error { c.sends.Add(1); return c.err }

func (c *failConn) Recv(buf []byte) (int, error) {
	p, ok := <-c.pkts
	if !ok {
		return 0, net.ErrClosed
	}
	return copy(buf, p), nil
}

func (c *failConn) Close() error              { return nil }
func (c *failConn) Transport() wire.Transport { return wire.TransportUDP }

// syncBuf is a log sink safe for the forwarding goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestSendFailuresCounted: packets the phone fails to send (kernel refusal)
// are counted per direction, reported in the stats message and logged at
// Warn (the phone core logs at Info, so the old Debug line never showed),
// and they are not filter drops.
func TestSendFailuresCounted(t *testing.T) {
	const n = 10
	tests := []struct {
		name    string
		up      bool   // to the server (fromHub) or to the hub (fromServer)
		wantErr string // in the log line
	}{
		// EMSGSIZE: a DF datagram larger than the cellular interface MTU.
		{"to server over cellular", true, "message too long"},
		// The kernel refuses UDP to port 0 (EINVAL), a stand-in for
		// ENOBUFS or ENETUNREACH on the Wi-Fi socket.
		{"to hub over wifi", false, "invalid argument"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHub(t)
			key, err := crypto.GenerateKeypair()
			if err != nil {
				t.Fatal(err)
			}
			var logs syncBuf
			// Same handler as the phone core (mobile/core.go): Info level.
			r, err := New(Config{Key: key, Hub: h.payload(), Name: "anna", Log: slog.New(slog.NewTextHandler(&logs, nil))})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctl, err := control.Dial(ctx, &net.Dialer{}, h.ln.Addr().String(), key, h.key.Public)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ctl.Close() })
			hubCtl := h.accept()
			wifi := udp(t)
			l := &link{r: r, ctl: ctl, welcome: control.Welcome{PathID: 3}, wifi: wifi, done: make(chan struct{})}
			fc := &failConn{err: syscall.EMSGSIZE, pkts: make(chan []byte, n)}
			u := &upstream{uri: "udp://192.0.2.1:51900", conn: fc}

			if tc.up {
				hub := udp(t)
				l.hub = hub.LocalAddr().(*net.UDPAddr).AddrPort()
				l.up.Store(u)
				done := make(chan struct{})
				go func() { l.fromHub(); close(done) }()
				b1, _ := wire.AppendRelay(nil, wire.RelayMsg{Kind: wire.RelayToServer, PathID: 3, Payload: make([]byte, 1397)})
				to := wifi.LocalAddr().(*net.UDPAddr).AddrPort()
				for range n {
					if _, err := hub.WriteToUDPAddrPort(b1, to); err != nil {
						t.Fatal(err)
					}
				}
				for deadline := time.Now().Add(5 * time.Second); fc.sends.Load() < n; {
					if time.Now().After(deadline) {
						t.Fatalf("%d sends, want %d", fc.sends.Load(), n)
					}
					time.Sleep(5 * time.Millisecond)
				}
				_ = wifi.Close()
				<-done
			} else {
				l.hub = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0)
				for range n {
					fc.pkts <- outer(0xBB)
				}
				close(fc.pkts)
				l.fromServer(u)
			}

			st := r.Stats()
			got, other := st.SendErrUp, st.SendErrDown
			if !tc.up {
				got, other = other, got
			}
			if got != n || other != 0 || st.Dropped != 0 || st.BytesUp != 0 || st.BytesDown != 0 {
				t.Fatalf("Stats %+v: want %d send errors in this direction only", st, n)
			}

			if err := l.sendStats(); err != nil {
				t.Fatal(err)
			}
			m := recvType(t, hubCtl, control.TypeStats).(*control.Stats)
			mGot, mOther := m.SendErrorsUp, m.SendErrorsDown
			if !tc.up {
				mGot, mOther = mOther, mGot
			}
			if mGot != n || mOther != 0 || m.Dropped != 0 {
				t.Fatalf("stats message %+v", m)
			}

			out := logs.String()
			if c := strings.Count(out, "level=WARN"); c != 1 {
				t.Fatalf("%d Warn lines for a burst of %d, want 1:\n%s", c, n, out)
			}
			// The error text is the Linux one; Windows words it differently.
			if !strings.Contains(out, "failures=1 ") || (runtime.GOOS == "linux" && !strings.Contains(out, tc.wantErr)) {
				t.Fatalf("log line without the count or the error:\n%s", out)
			}
		})
	}
}

// TestSendErrsRateLimit: the first failure is logged at once, then at most
// one line per sendErrLogEvery, each with the failures since the previous
// line; the counter counts every failure.
func TestSendErrsRateLimit(t *testing.T) {
	type line struct {
		at       time.Duration
		failures string
	}
	tests := []struct {
		name  string
		fails []time.Duration
		want  []line
	}{
		{"one failure", []time.Duration{0}, []line{{0, "1"}}},
		{"burst in one second", []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond, time.Second},
			[]line{{0, "1"}}},
		{"bursts over half a minute",
			[]time.Duration{0, time.Second, 2 * time.Second, 11 * time.Second, 12 * time.Second, 30 * time.Second},
			[]line{{0, "1"}, {11 * time.Second, "3"}, {30 * time.Second, "2"}}},
		{"exactly the interval apart", []time.Duration{0, sendErrLogEvery, 2 * sendErrLogEvery},
			[]line{{0, "1"}, {sendErrLogEvery, "1"}, {2 * sendErrLogEvery, "1"}}},
	}
	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []line
			var at time.Duration // of the failure being added
			log := slog.New(recordHandler(func(r slog.Record) {
				l := line{at: at}
				r.Attrs(func(a slog.Attr) bool {
					if a.Key == "failures" {
						l.failures = a.Value.String()
					}
					return true
				})
				got = append(got, l)
			}))
			var s sendErrs
			for _, at = range tc.fails {
				s.add(log, t0.Add(at), "send to server failed", "udp://x", errors.New("boom"))
			}
			if s.n.Load() != uint64(len(tc.fails)) {
				t.Fatalf("counter %d, want %d", s.n.Load(), len(tc.fails))
			}
			if len(got) != len(tc.want) {
				t.Fatalf("lines %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("lines %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// recordHandler passes every record to f.
type recordHandler func(slog.Record)

func (recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h recordHandler) Handle(_ context.Context, r slog.Record) error {
	h(r)
	return nil
}
func (h recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordHandler) WithGroup(string) slog.Handler      { return h }
