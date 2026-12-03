package session

import (
	"net/netip"
	"testing"

	"github.com/zyndata/cross-stream/internal/wire"
)

// TestPathMoveReprobesMTU: the server's engine learns a path's MTU again
// when the path's datagrams start coming over UDP from a new address
// (another network, or off a TCP/WSS connection, where every probe size
// passes). A stream path that moves to another IP, or a path that moves onto
// a stream, keeps what it learned. Before, the first MTU was kept for good:
// learned over TCP, it stayed 1452 on a 1252-MTU UDP route.
func TestPathMoveReprobesMTU(t *testing.T) {
	a1 := netip.MustParseAddrPort("192.0.2.9:40000")
	a2 := netip.MustParseAddrPort("192.0.2.10:40001")
	tests := []struct {
		name               string
		fromStream, stream bool
		wantMTU            int
	}{
		{"stream to udp", true, false, 0},
		{"udp to udp", false, false, 0},
		{"udp to stream", false, true, 1452},
		{"stream to stream", true, true, 1452},
	}
	mk := func(stream bool) (Sender, *recorder) {
		if stream {
			r := &streamRecorder{}
			return r, &r.recorder
		}
		r := &recorder{}
		return r, r
	}
	const id = 5
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newPair(t)
			keysFromPair(t, p)
			p.hub.SetPath(id, srvAddr, p.hubOut)
			send := func(from netip.AddrPort, conn Sender) {
				t.Helper()
				if err := p.hub.SendOn(id, &wire.PathGone{PathID: 250}); err != nil {
					t.Fatal(err)
				}
				pkt, _ := p.hubOut.last(t)
				if _, err := deliver(p.srv, pkt, from, conn); err != nil {
					t.Fatal(err)
				}
			}
			mtu := func() int {
				t.Helper()
				for _, ps := range p.srv.Stats().Bond.Paths {
					if ps.ID == id {
						return ps.MTU
					}
				}
				t.Fatal("server has no path 5")
				return 0
			}
			conn1, out1 := mk(tt.fromStream)
			send(a1, conn1) // a new path: ALIVE, probed on the next tick
			p.srv.Bond().Tick()
			n := len(p.hubOut.pkts)
			for _, pkt := range out1.pkts { // the hub answers the probes...
				if _, err := deliver(p.hub, pkt, srvAddr, p.hubOut); err != nil {
					t.Fatal(err)
				}
			}
			for _, pkt := range p.hubOut.pkts[n:] { // ...over the same connection
				if _, err := deliver(p.srv, pkt, a1, conn1); err != nil {
					t.Fatal(err)
				}
			}
			if got := mtu(); got != 1452 {
				t.Fatalf("MTU %d after the probes, want 1452", got)
			}
			conn2, _ := mk(tt.stream)
			send(a2, conn2)
			if got := mtu(); got != tt.wantMTU {
				t.Errorf("MTU %d after the move, want %d", got, tt.wantMTU)
			}
		})
	}
}
