package session

import (
	"net/netip"
	"testing"

	"github.com/zyndata/cross-stream/internal/wire"
)

var (
	roamOld = netip.MustParseAddrPort("198.51.100.50:5000")
	roamNew = netip.MustParseAddrPort("198.51.100.50:6000")
)

// roamDelivery delivers the hub's idx-th packet to the server from addr.
type roamDelivery struct {
	idx  int
	from netip.AddrPort
}

// TestRoamingPerPath: the hub sends packets on path 0 (fast) and path 1
// (slow, moved from roamOld to roamNew) with one shared counter; the server
// gets them in another order. Path 1 must follow its new address even when
// path 0's later packets (higher counters) arrive first, and a delayed
// packet from the old address must not move it back.
func TestRoamingPerPath(t *testing.T) {
	tests := []struct {
		name  string
		sends []uint8 // path of each hub packet, in send (counter) order
		recv  []roamDelivery
	}{
		{"only path moves", []uint8{1}, []roamDelivery{{0, roamNew}}},
		{"slow path behind a faster one", []uint8{1, 0},
			[]roamDelivery{{1, hubAddr}, {0, roamNew}}},
		{"slow path under load", []uint8{1, 0, 1, 0, 1, 0},
			[]roamDelivery{{1, hubAddr}, {0, roamNew}, {3, hubAddr}, {2, roamNew}, {5, hubAddr}, {4, roamNew}}},
		{"slow path overtaken twice", []uint8{1, 1, 0},
			[]roamDelivery{{2, hubAddr}, {1, roamNew}, {0, roamOld}}},
		{"late packet of the path", []uint8{1, 1},
			[]roamDelivery{{1, roamNew}, {0, roamOld}}},
		{"late packet behind other paths", []uint8{1, 0, 1},
			[]roamDelivery{{2, roamNew}, {1, hubAddr}, {0, roamOld}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newPair(t)
			p.hub.SetPath(1, srvAddr, p.hubOut)
			conns := map[netip.AddrPort]*recorder{roamOld: {}, roamNew: {}, hubAddr: p.srvOut}
			// The server learns path 1 at its old address.
			if err := p.hub.SendOn(1, &wire.Ping{TS: 1}); err != nil {
				t.Fatal(err)
			}
			first, _ := p.hubOut.last(t)
			if _, err := deliver(p.srv, first, roamOld, conns[roamOld]); err != nil {
				t.Fatal(err)
			}
			var pkts [][]byte
			for i, id := range tt.sends {
				if err := p.hub.SendOn(id, &wire.Ping{TS: uint64(10 + i)}); err != nil {
					t.Fatal(err)
				}
				pkt, _ := p.hubOut.last(t)
				pkts = append(pkts, pkt)
			}
			for _, d := range tt.recv {
				if _, err := deliver(p.srv, pkts[d.idx], d.from, conns[d.from]); err != nil {
					t.Fatalf("packet %d from %v: %v", d.idx, d.from, err)
				}
			}
			if a, _ := p.srv.PathAddr(1); a != roamNew {
				t.Fatalf("path 1 at %v, want %v", a, roamNew)
			}
			if err := p.srv.SendOn(1, &wire.Ping{TS: 99}); err != nil {
				t.Fatal(err)
			}
			if _, to := conns[roamNew].last(t); to != roamNew {
				t.Fatalf("server sent path 1 to %v, want %v", to, roamNew)
			}
		})
	}
}

// TestRoamingPerPathRekey: new keys start a path's count again (counter 0
// of the new keys moves a path heard at a higher counter of the old ones),
// and a late packet of the old keys never moves a known path.
func TestRoamingPerPathRekey(t *testing.T) {
	p := newPair(t)
	p.hub.SetPath(1, srvAddr, p.hubOut)
	oldConn, newConn := &recorder{}, &recorder{}
	var late []byte
	for i := range 4 {
		if err := p.hub.SendOn(1, &wire.Ping{TS: uint64(i)}); err != nil {
			t.Fatal(err)
		}
		pkt, _ := p.hubOut.last(t)
		if i == 2 {
			late = pkt // old keys, delivered after the rekey
			continue
		}
		if _, err := deliver(p.srv, pkt, roamOld, oldConn); err != nil {
			t.Fatal(err)
		}
	}
	p.handshake(t)
	if err := p.hub.SendOn(1, &wire.Ping{TS: 10}); err != nil {
		t.Fatal(err)
	}
	pkt, _ := p.hubOut.last(t)
	if _, err := deliver(p.srv, pkt, roamNew, newConn); err != nil {
		t.Fatalf("first packet of the new keys: %v", err)
	}
	if a, _ := p.srv.PathAddr(1); a != roamNew {
		t.Fatalf("new keys did not move path 1: at %v", a)
	}
	if _, err := deliver(p.srv, late, roamOld, oldConn); err != nil {
		t.Fatalf("late packet of the old keys: %v", err)
	}
	if a, _ := p.srv.PathAddr(1); a != roamNew {
		t.Fatalf("a late packet of the old keys moved path 1 to %v", a)
	}
}
