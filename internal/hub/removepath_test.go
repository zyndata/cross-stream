package hub

import (
	"errors"
	"net/netip"
	"sync"
	"testing"

	"github.com/zyndata/cross-stream/internal/crypto"
	"github.com/zyndata/cross-stream/internal/session"
	"github.com/zyndata/cross-stream/internal/wire"
)

// pktRecorder is a session.Sender that keeps every packet, or fails every
// write (a stopped local link: errLocalDown).
type pktRecorder struct {
	mu   sync.Mutex
	fail bool
	pkts [][]byte
}

func (r *pktRecorder) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return 0, errors.New("link down")
	}
	r.pkts = append(r.pkts, append([]byte(nil), b...))
	return len(b), nil
}

func (r *pktRecorder) sent() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pkts
}

// sessionKeys runs a Noise handshake and returns the hub's and the
// server's transport keys.
func sessionKeys(t *testing.T) (hub, srv crypto.Keys) {
	t.Helper()
	hubKP, srvKP := mustKeypair(t), mustKeypair(t)
	in, err := crypto.NewInitiator(hubKP, srvKP.Public)
	if err != nil {
		t.Fatal(err)
	}
	init, err := in.WriteInit(nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := crypto.NewResponder(srvKP)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.ReadInit(init); err != nil {
		t.Fatal(err)
	}
	resp, srv, err := r.WriteResp(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, hub, err = in.ReadResp(resp); err != nil {
		t.Fatal(err)
	}
	return hub, srv
}

// TestRemovePathGoneOnOtherPath: PATH_GONE for a path that leaves goes out
// on a remaining path, also when the leaving one is the best path (a relay
// that already closed its socket drops it, a stopped local link fails it).
func TestRemovePathGoneOnOtherPath(t *testing.T) {
	addr := netip.MustParseAddrPort("203.0.113.1:51900")
	for _, tt := range []struct {
		name    string
		failing bool // the leaving path's sender fails (local link down)
	}{
		{"relay left", false},
		{"local link down", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hubKeys, srvKeys := sessionKeys(t)
			s := session.New(77, session.Options{})
			s.InstallKeys(hubKeys, true)
			leaving, staying := &pktRecorder{fail: tt.failing}, &pktRecorder{}
			s.AddPath(1, addr, leaving, true)
			s.AddPath(2, addr, staying, true)
			if id, _ := s.Bond().BestPath(); id != 1 {
				t.Fatalf("best path %d, want the leaving path 1", id)
			}
			c := &Client{}
			c.sess.Store(s)
			c.RemovePath(1)

			if n := len(leaving.sent()); n != 0 {
				t.Errorf("%d packets on the removed path", n)
			}
			pkts := staying.sent()
			if len(pkts) != 1 {
				t.Fatalf("%d packets on the remaining path, want 1 (PATH_GONE)", len(pkts))
			}
			srv := session.New(77, session.Options{})
			srv.InstallKeys(srvKeys, false)
			h, _, err := wire.ParseHeader(pkts[0])
			if err != nil {
				t.Fatal(err)
			}
			frames, err := srv.Open(h, pkts[0], addr, &pktRecorder{})
			if err != nil {
				t.Fatal(err)
			}
			if len(frames) != 1 {
				t.Fatalf("frames %v, want PATH_GONE", frames)
			}
			if g, ok := frames[0].(*wire.PathGone); !ok || g.PathID != 1 || h.PathID != 2 {
				t.Fatalf("sent %#v on path %d, want PATH_GONE for path 1 on path 2", frames[0], h.PathID)
			}
		})
	}
}
