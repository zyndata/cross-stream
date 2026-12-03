package direct

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"

	"github.com/zyndata/cross-stream/internal/wire"
)

// dnsMsg is a DNS header with id, a query or (answer) a response.
func dnsMsg(id uint16, answer bool) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b, id)
	if answer {
		b[2] = 0x80
	}
	return b
}

// A UDP flow to port 53 used to stay UDPIdle (60 s) after its answer; the
// hub forwarder makes one flow per query, so they piled up on the relay.
func TestStackDNSFlowEndsWhenAnswered(t *testing.T) {
	tests := []struct {
		name    string
		port    uint16
		queries []uint16 // ids sent on one client socket
		answers []uint16 // ids answered, in this order
		open    []int    // flows open after each answer
	}{
		{"one query", 53, []uint16{7}, []uint16{7}, []int{0}},
		{"A and AAAA in parallel", 53, []uint16{1, 2}, []uint16{2, 1}, []int{1, 0}},
		{"other port: idle timeout only", 123, []uint16{7}, []uint16{7}, []int{1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, []Relay{{ID: "a"}}, time.Minute)
			dst := &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{9, 9, 9, 9}), Port: tt.port}
			c, err := gonet.DialUDP(e.client, nil, dst, ipv4.ProtocolNumber)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			var flowID uint32
			for _, id := range tt.queries {
				if _, err := c.Write(dnsMsg(id, false)); err != nil {
					t.Fatal(err)
				}
				select {
				case m := <-e.udpOut:
					flowID = m.FlowID
				case <-time.After(5 * time.Second):
					t.Fatal("no B4 datagram")
				}
			}
			buf := make([]byte, 100)
			for i, id := range tt.answers {
				e.s.HandleUDP("a", flowID, dnsMsg(id, true))
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				if n, err := c.Read(buf); err != nil || binary.BigEndian.Uint16(buf[:n]) != id {
					t.Fatalf("answer %d: %x, %v", id, buf[:n], err)
				}
				want := tt.open[i]
				waitFor(t, "flow count", func() bool { return e.s.Stats().UDP == want })
			}
			time.Sleep(50 * time.Millisecond)
			if got, want := e.s.Stats().UDP, tt.open[len(tt.open)-1]; got != want {
				t.Fatalf("%d UDP flows open, want %d", got, want)
			}
			if tt.open[len(tt.open)-1] == 0 { // a later query is a new flow
				if _, err := c.Write(dnsMsg(99, false)); err != nil {
					t.Fatal(err)
				}
				select {
				case m := <-e.udpOut:
					if m.FlowID == flowID || m.Kind != wire.RelayUDPOut {
						t.Fatalf("query after the end: %+v, want a new flow", m)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no B4 datagram for a query after the end")
				}
			}
		})
	}
}

// The same on a local uplink: the hub's own socket to the server ends with
// the answer.
func TestStackLocalDNSFlowEnds(t *testing.T) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	go func() { // a DNS server: answers every query
		buf := make([]byte, 100)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			buf[2] |= 0x80
			_, _ = pc.WriteTo(buf[:n], from)
		}
	}()
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, pc.LocalAddr().String())
	}
	e := newEnv(t, []Relay{{ID: "u1", Dial: dial}}, time.Minute)
	c, err := gonet.DialUDP(e.client, nil, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{9, 9, 9, 9}), Port: 53}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Write(dnsMsg(5, false)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := c.Read(buf); err != nil || binary.BigEndian.Uint16(buf[:n]) != 5 {
		t.Fatalf("answer: %x, %v", buf[:n], err)
	}
	waitFor(t, "answered local DNS flow closed", func() bool { return e.s.Stats().UDP == 0 })
}
