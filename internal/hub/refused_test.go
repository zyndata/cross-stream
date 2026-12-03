package hub

import (
	"net/netip"
	"testing"

	"github.com/zyndata/cross-stream/internal/crypto"
	"github.com/zyndata/cross-stream/internal/session"
	"github.com/zyndata/cross-stream/internal/wire"
)

// keepNth is a session.Sender that keeps the packets whose send index is in
// keep (the sender's counter of its first keys equals that index).
type keepNth struct {
	n    int
	keep map[int][]byte
}

func (k *keepNth) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) {
	if _, ok := k.keep[k.n]; ok {
		k.keep[k.n] = append([]byte(nil), b...)
	}
	k.n++
	return len(b), nil
}

// TestStatusShowsRefusedPackets: packets from the server that the hub's
// session refuses (below the replay window: a stream path's backlog after
// a stall; failed authentication or too short) are counted in the session
// and shown in the hub status. Before, only the server showed its side, so
// download-direction drops looked like carrier loss in the field test.
func TestStatusShowsRefusedPackets(t *testing.T) {
	hubKeys, srvKeys := sessionKeys(t)
	hubSess := session.New(41, session.Options{})
	hubSess.InstallKeys(hubKeys, true)
	srv := session.New(41, session.Options{})
	srv.InstallKeys(srvKeys, false)
	addr := netip.MustParseAddrPort("203.0.113.9:51900")
	// The server's keys are confirmed by the hub's first packet.
	first := &pktRecorder{}
	hubSess.SetPath(1, addr, first)
	if err := hubSess.SendOn(1, &wire.Ping{}); err != nil {
		t.Fatal(err)
	}
	h, _, err := wire.ParseHeader(first.sent()[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Open(h, first.sent()[0], addr, &pktRecorder{}); err != nil {
		t.Fatal(err)
	}
	sink := &keepNth{keep: map[int][]byte{0: nil, crypto.ReplayWindowSize: nil}}
	srv.SetPath(1, addr, sink)
	for range crypto.ReplayWindowSize + 1 {
		if err := srv.SendOn(1, &wire.Ping{}); err != nil {
			t.Fatal(err)
		}
	}
	open := func(pkt []byte) error {
		h, _, err := wire.ParseHeader(pkt)
		if err != nil {
			h = wire.Header{Type: wire.TypeData, SessionID: 41}
		}
		_, err = hubSess.Open(h, pkt, addr, &pktRecorder{})
		return err
	}
	if err := open(sink.keep[crypto.ReplayWindowSize]); err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), sink.keep[crypto.ReplayWindowSize]...)
	bad[len(bad)-1] ^= 1
	for _, pkt := range [][]byte{sink.keep[0], bad, {1, 2, 3}} { // too old, forged, too short
		if err := open(pkt); err == nil {
			t.Fatal("refused packet opened")
		}
	}

	c := &Client{}
	c.init()
	c.sess.Store(hubSess)
	if r := c.Report(); r.TooOld != 1 || r.Rejected != 2 {
		t.Fatalf("report too old %d rejected %d, want 1 and 2", r.TooOld, r.Rejected)
	}
	d := newTestDaemon(t, shortTemp(t), DaemonConfig{})
	d.client.Store(c)
	st := d.Status()
	if st.Bond == nil || st.Bond.RxTooOld != 1 || st.Bond.RxRejected != 2 {
		t.Fatalf("status bond %+v, want rx_too_old 1 and rx_rejected 2", st.Bond)
	}
}
