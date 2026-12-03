package direct

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"

	"github.com/zyndata/cross-stream/internal/wire"
)

// isSYN mirrors the hub's tcpSYN: the first packet of a new connection.
func isSYN(pkt []byte) bool {
	if len(pkt) < 20 || pkt[0]>>4 != 4 || pkt[9] != protoTCP || binary.BigEndian.Uint16(pkt[6:8])&0x3fff != 0 {
		return false
	}
	ihl := int(pkt[0]&0x0f) * 4
	return ihl >= 20 && len(pkt) >= ihl+14 && pkt[ihl+13]&0x12 == 0x02
}

// gatedEnv is a Stack with PEP interception behind the hub's TUN gate (as
// in tunnel mode): only SYNs and packets of registered intercepted flows
// reach the netstack, every other client packet "goes to the tunnel".
type gatedEnv struct {
	s        *Stack
	client   *stack.Stack
	toTunnel atomic.Int64
	// mute: the client vanishes right after its FIN (later packets lost)
	mute, finned atomic.Bool
}

func newGatedEnv(t *testing.T, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *gatedEnv {
	t.Helper()
	e := &gatedEnv{}
	cep := channel.New(1024, DefaultMTU, "")
	e.client = stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	if err := e.client.CreateNIC(1, cep); err != nil {
		t.Fatal(err)
	}
	pa := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddrFrom4([4]byte{10, 0, 0, 2}).WithPrefix()}
	if err := e.client.AddProtocolAddress(1, pa, stack.AddressProperties{}); err != nil {
		t.Fatal(err)
	}
	e.client.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
	tw := tcpip.TCPTimeWaitTimeoutOption(200 * time.Millisecond) // the client may reuse its port soon
	if err := e.client.SetTransportProtocolOption(tcp.ProtocolNumber, &tw); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{
		Relays:    func() []Relay { return nil },
		Token:     func() [wire.ProxyTokenLen]byte { return testToken },
		SendUDP:   func(string, []byte) error { return nil },
		Intercept: func(FlowKey) (Relay, bool) { return Relay{ID: "pep", Dial: dial}, true },
		Output: func(pkt []byte) {
			pb := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(pkt)})
			cep.InjectInbound(header.IPv4ProtocolNumber, pb)
			pb.DecRef()
		},
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	type delayed struct {
		pkt []byte
		due time.Time
	}
	lan := make(chan delayed, 1024)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			pb := cep.ReadContext(ctx)
			if pb == nil {
				close(lan)
				return
			}
			v := pb.ToView()
			lan <- delayed{append([]byte(nil), v.AsSlice()...), time.Now().Add(2 * time.Millisecond)}
			v.Release()
			pb.DecRef()
		}
	}()
	go func() { // in order, after the LAN delay, through the hub's gate
		for d := range lan {
			time.Sleep(time.Until(d.due))
			switch {
			case e.finned.Load():
			case s.OwnsIntercepted(d.pkt) || isSYN(d.pkt):
				s.Inject(d.pkt)
				e.finned.Store(e.mute.Load() && tcpFlags(d.pkt)&0x01 != 0)
			default:
				e.toTunnel.Add(1)
			}
		}
	}()
	t.Cleanup(func() { cancel(); s.Close(); e.client.Close(); cep.Close(); e.client.Wait() })
	return e
}

// tcpFlags returns the TCP flags of an IPv4 packet.
func tcpFlags(pkt []byte) byte {
	ihl := int(pkt[0]&0x0f) * 4
	if len(pkt) < ihl+14 {
		return 0
	}
	return pkt[ihl+13]
}

// connect opens a client connection from port to dst; false if the
// netstack did not answer within wait.
func (e *gatedEnv) connect(t *testing.T, port uint16, dst tcpip.FullAddress, wait time.Duration) (*waiter.Queue, tcpip.Endpoint, bool) {
	t.Helper()
	wq := new(waiter.Queue)
	ep, terr := e.client.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, wq)
	if terr != nil {
		t.Fatal(terr)
	}
	ep.SocketOptions().SetReuseAddress(true)
	if terr := ep.Bind(tcpip.FullAddress{Port: port}); terr != nil {
		t.Fatalf("bind %d: %v", port, terr)
	}
	we, ch := waiter.NewChannelEntry(waiter.WritableEvents | waiter.EventHUp | waiter.EventErr)
	wq.EventRegister(&we)
	defer wq.EventUnregister(&we)
	if terr := ep.Connect(dst); terr != nil {
		if _, started := terr.(*tcpip.ErrConnectStarted); !started {
			t.Fatalf("connect: %v", terr)
		}
	}
	select {
	case <-ch:
	case <-time.After(wait):
		ep.Abort()
		return nil, nil, false
	}
	if ep.LastError() != nil {
		ep.Close()
		return nil, nil, false
	}
	return wq, ep, true
}

// lingering lists netstack TCP endpoints that still wait for the client.
func (e *gatedEnv) lingering() []string {
	var out []string
	for _, te := range e.s.st.RegisteredEndpoints() {
		if ep, ok := te.(*tcp.Endpoint); ok && !closeDone(ep) {
			out = append(out, tcp.EndpointState(ep.State()).String())
		}
	}
	return out
}

// endingConn is a remote side that sends data, then ends with end
// (io.EOF: the origin closed; another error: the PEP stream was reset). It
// accepts whatever the client writes.
type endingConn struct {
	net.Conn
	data []byte
	end  error
}

func (c *endingConn) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, c.end
	}
	n := copy(p, c.data)
	c.data = c.data[n:]
	return n, nil
}

func (c *endingConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *endingConn) CloseWrite() error           { return nil }

// A finished flow used to be unregistered the moment splice returned: when
// the client had closed first, its ACK of the netstack's FIN went to the
// tunnel, the endpoint stayed in LAST_ACK resending its FIN for ~15 min
// and a new connection from the same port reached that endpoint instead of
// the forwarder.
func TestClosedFlowLetsClientFinish(t *testing.T) {
	tests := []struct {
		name         string
		originFirst  bool
		silent       bool // the client vanishes after its FIN: RST after CloseWait
		reusePortTry bool
	}{
		{"client closes first", false, false, true},
		{"origin closes first", true, false, false},
		{"client vanishes after its FIN", false, true, false},
	}
	dst := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{203, 0, 113, 5}), Port: 443}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			echo := echoServer(t)
			dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
				if tt.originFirst {
					a, b := net.Pipe()
					_ = b.Close()
					return &endingConn{Conn: a, end: io.EOF}, nil
				}
				var d net.Dialer
				return d.DialContext(ctx, "tcp4", echo)
			}
			e := newGatedEnv(t, dial)
			e.s.closeWait = 300 * time.Millisecond
			e.mute.Store(tt.silent)
			port := uint16(40000 + i)
			wq, ep, ok := e.connect(t, port, dst, 5*time.Second)
			if !ok {
				t.Fatal("connect failed")
			}
			if tt.originFirst { // wait for the origin's FIN, then close
				we, ch := waiter.NewChannelEntry(waiter.ReadableEvents)
				wq.EventRegister(&we)
				for {
					_, terr := ep.Read(io.Discard, tcpip.ReadOptions{})
					if _, again := terr.(*tcpip.ErrWouldBlock); !again {
						break
					}
					select {
					case <-ch:
					case <-time.After(5 * time.Second):
						t.Fatal("no FIN from the netstack")
					}
				}
				wq.EventUnregister(&we)
			}
			ep.Close()
			waitFor(t, "flow removed", func() bool { return e.s.Stats().Intercepted == 0 })
			time.Sleep(100 * time.Millisecond) // a few LAN round trips
			if n := e.toTunnel.Load(); n != 0 {
				t.Errorf("%d client packets of the finished flow went to the tunnel", n)
			}
			if l := e.lingering(); len(l) != 0 {
				t.Errorf("netstack endpoints still waiting for the client: %v", l)
			}
			if !tt.reusePortTry {
				return
			}
			time.Sleep(300 * time.Millisecond) // the client's TIME_WAIT ends
			if _, ep2, ok := e.connect(t, port, dst, 3*time.Second); !ok {
				t.Error("a new connection from the same port did not connect")
			} else {
				ep2.Close()
			}
		})
	}
}

// A remote error (STREAM_RESET, dead relay connection) used to reach the
// client as a clean FIN, so a truncated download looked complete.
func TestRemoteErrorResetsClient(t *testing.T) {
	tests := []struct {
		name    string
		end     error
		wantRST bool
	}{
		{"origin closes: FIN", io.EOF, false},
		{"stream reset: RST", errors.New("pep: stream reset by peer (code 0)"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := bytes.Repeat([]byte("d"), 1000)
			dial := func(context.Context, string, string) (net.Conn, error) {
				a, b := net.Pipe()
				_ = b.Close()
				return &endingConn{Conn: a, data: append([]byte(nil), body...), end: tt.end}, nil
			}
			claim := func(FlowKey) (Relay, bool) { return Relay{ID: "pep", Dial: dial}, true }
			e := newEnv(t, nil, time.Minute, func(c *Config) { c.Intercept = claim })
			c, err := e.dial(t, "203.0.113.5:80")
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			got, err := io.ReadAll(c)
			switch {
			case tt.wantRST && (err == nil || errors.Is(err, os.ErrDeadlineExceeded)):
				t.Fatalf("client read %d bytes, err %v; want a connection reset", len(got), err)
			case !tt.wantRST && (err != nil || !bytes.Equal(got, body)):
				t.Fatalf("client read %d bytes, err %v; want %d bytes and a clean EOF", len(got), err, len(body))
			}
		})
	}
}
