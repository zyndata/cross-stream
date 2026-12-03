package server

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/zyndata/cross-stream/internal/crypto"
	"github.com/zyndata/cross-stream/internal/session"
	"github.com/zyndata/cross-stream/internal/wire"
)

// keepSink is a session.Sender that keeps the packets whose send index is
// in keep and drops the others.
type keepSink struct {
	n    int
	keep map[int][]byte
}

func (k *keepSink) WriteToUDPAddrPort(b []byte, _ netip.AddrPort) (int, error) {
	if _, ok := k.keep[k.n]; ok {
		k.keep[k.n] = append([]byte(nil), b...)
	}
	k.n++
	return len(b), nil
}

// transportKeys runs a Noise handshake and returns the hub's and the
// server's transport keys.
func transportKeys(t *testing.T) (hub, srv crypto.Keys) {
	t.Helper()
	hubKP, err := crypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	srvKP, err := crypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	in, err := crypto.NewInitiator(hubKP, srvKP.Public)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := in.WriteInit(nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := crypto.NewResponder(srvKP)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.ReadInit(msg); err != nil {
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

// TestSessionsReportRefusedPackets: packets below the replay window and
// packets that fail authentication are counted apart, in the admin
// sessions and in the metrics.
func TestSessionsReportRefusedPackets(t *testing.T) {
	hubKeys, srvKeys := transportKeys(t)
	hub := session.New(9, session.Options{})
	hub.InstallKeys(hubKeys, true)
	srv := session.New(9, session.Options{})
	srv.InstallKeys(srvKeys, false)
	addr := netip.MustParseAddrPort("198.51.100.7:40000")
	sink := &keepSink{keep: map[int][]byte{0: nil, crypto.ReplayWindowSize: nil}}
	hub.SetPath(0, addr, sink)
	for range crypto.ReplayWindowSize + 1 {
		if err := hub.SendOn(0, &wire.Ping{}); err != nil {
			t.Fatal(err)
		}
	}
	open := func(pkt []byte) error {
		h, _, err := wire.ParseHeader(pkt)
		if err != nil {
			h = wire.Header{Type: wire.TypeData, SessionID: 9}
		}
		_, err = srv.Open(h, pkt, addr, &keepSink{})
		return err
	}
	if err := open(sink.keep[crypto.ReplayWindowSize]); err != nil {
		t.Fatal(err)
	}
	for _, pkt := range [][]byte{sink.keep[0], {1, 2, 3}} { // too old, too short
		if err := open(pkt); err == nil {
			t.Fatal("refused packet opened")
		}
	}

	s := &Server{byID: map[uint32]*hubSession{9: {hub: HubRecord{Name: "t1"}, sess: srv, names: map[uint8]string{}}}}
	ss, err := s.Sessions(context.Background())
	if err != nil || len(ss) != 1 {
		t.Fatalf("sessions %+v %v", ss, err)
	}
	if ss[0].RxTooOld != 1 || ss[0].RxRejected != 1 {
		t.Fatalf("too old %d rejected %d, want 1 and 1", ss[0].RxTooOld, ss[0].RxRejected)
	}
	var b strings.Builder
	s.writeMetrics(context.Background(), &b)
	for _, w := range []string{`xs_hub_rx_too_old_total{hub="t1"} 1` + "\n", `xs_hub_rx_rejected_total{hub="t1"} 1` + "\n",
		"# TYPE xs_hub_rx_too_old_total counter", "# TYPE xs_hub_rx_rejected_total counter"} {
		if !strings.Contains(b.String(), w) {
			t.Errorf("metrics lack %q:\n%s", w, b.String())
		}
	}
}
