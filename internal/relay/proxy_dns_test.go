package relay

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// dnsServer answers every datagram with a copy that has the DNS QR bit set
// (anything shorter than a DNS header comes back as it is).
func dnsServer(t *testing.T) netip.AddrPort {
	t.Helper()
	c := udp(t)
	t.Cleanup(func() { _ = c.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := c.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			if n >= 12 {
				buf[2] |= 0x80
			}
			_, _ = c.WriteToUDPAddrPort(buf[:n], from)
		}
	}()
	return c.LocalAddr().(*net.UDPAddr).AddrPort()
}

// The hub's DNS forwarder sends every query from a new source port, so in
// DIRECT mode each query is a new proxy flow. Flows to port 53 used to stay
// 60 s, so the 257th query within a minute found the 256-flow table full
// and was dropped without an answer.
func TestProxyDNSFlowsEndWhenAnswered(t *testing.T) {
	query := func(id uint16) []byte {
		b := make([]byte, 12)
		binary.BigEndian.PutUint16(b, id)
		binary.BigEndian.PutUint16(b[4:], 1) // one question (header only is enough here)
		return b
	}
	tests := []struct {
		name      string
		flows     int
		payload   func(i int) []byte
		wantFlows int // open after the answers
	}{
		{"one query per flow", ProxyMaxUDPFlows + 44, func(i int) []byte { return query(uint16(i)) }, 0},
		{"not DNS on port 53 stays", 3, func(int) []byte { return []byte("vpn") }, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst := dnsServer(t)
			e := newProxyEnv(t, Config{dnsPort: dst.Port()})
			for i := range tt.flows {
				b4, err := wire.AppendRelay(nil, wire.RelayMsg{Kind: wire.RelayUDPOut, FlowID: uint32(i + 1), Dst: dst, Payload: tt.payload(i)})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.h.data.WriteToUDPAddrPort(b4, e.data); err != nil {
					t.Fatal(err)
				}
				got, _ := readUDPKind(t, e.h.data, wire.RelayUDPIn)
				if m, err := wire.ParseRelay(got); err != nil || m.FlowID != uint32(i+1) {
					t.Fatalf("query %d: B5 %+v, %v", i, m, err)
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for e.r.Stats().ProxyFlows != tt.wantFlows {
				if time.Now().After(deadline) {
					t.Fatalf("%d flows open, want %d", e.r.Stats().ProxyFlows, tt.wantFlows)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if d := e.r.Stats().Dropped; d != 0 {
				t.Errorf("%d datagrams dropped", d)
			}
		})
	}
}
