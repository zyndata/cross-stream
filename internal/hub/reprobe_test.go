package hub

import (
	"net/netip"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/session"
	"github.com/zyndata/cross-stream/internal/wire"
)

// discardSender is a session.Sender that drops every packet.
type discardSender struct{}

func (discardSender) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) { return len(b), nil }

// TestClientReprobesPathMTU: a path added again (a relay or local link that
// reconnected, maybe over another network or transport) starts a new MTU
// probe round at once; ReprobePathMTU (a relay sent to another endpoint)
// starts one after its delay. Before, the MTU learned first was kept for good
// (a TCP endpoint passes every probe size). Without a re-probe the next
// round would come only after the 3 s probe wait.
func TestClientReprobesPathMTU(t *testing.T) {
	addr := netip.MustParseAddrPort("10.0.0.3:1")
	tests := []struct {
		name  string
		act   func(c *Client)
		after time.Duration // the probe round is due this long after act
	}{
		{"path added again", func(c *Client) { c.AddPath(3, addr, discardSender{}, wire.PathConfig{}) }, 0},
		{"endpoint moved", func(c *Client) { c.ReprobePathMTU(3, relayReprobeDelay) }, relayReprobeDelay},
	}
	const round = 1452 + 1400 + 1340 + 1280 // outer bytes of one probe round
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			s := session.New(1, session.Options{Now: func() time.Time { return now }})
			c := &Client{}
			c.init()
			c.sess.Store(s)
			c.AddPath(3, addr, discardSender{}, wire.PathConfig{})
			s.AddPath(3, addr, discardSender{}, true) // ALIVE: probed
			s.Bond().HoldAlive(3, now.Add(time.Hour)) // no PONGs come back
			// tick advances the clock by d, runs the engine and returns the
			// bytes the path sent (no keys: counted, then dropped).
			tick := func(d time.Duration) uint64 {
				before := s.Bond().Stats().Paths[0].TxBytes
				now = now.Add(d)
				s.Bond().Tick()
				return s.Bond().Stats().Paths[0].TxBytes - before
			}
			if got := tick(0); got < round {
				t.Fatalf("first round: %d bytes, want ≥ %d", got, round)
			}
			tick(500 * time.Millisecond) // the floor probe (nothing answered)
			tt.act(c)
			if tt.after > 0 {
				if got := tick(tt.after / 2); got >= round {
					t.Fatalf("%d bytes before the delay ran out, want no probe round", got)
				}
			}
			if got := tick(max(tt.after/2, time.Millisecond)); got < round {
				t.Fatalf("%d bytes after the re-probe was due, want a probe round (≥ %d)", got, round)
			}
		})
	}
}
