package transport

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zyndata/cross-stream/internal/wire"
)

// sysctlInt reads an integer from /proc/sys/net/core (the test skips when it
// cannot).
func sysctlInt(t *testing.T, name string) int {
	t.Helper()
	b, err := os.ReadFile("/proc/sys/net/core/" + name)
	if err != nil {
		t.Skipf("%s: %v", name, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Skipf("%s: %v", name, err)
	}
	return n
}

func sockBuf(t *testing.T, c *net.UDPConn, opt int) int {
	t.Helper()
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	var gerr error
	if err := rc.Control(func(fd uintptr) { n, gerr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, opt) }); err != nil || gerr != nil {
		t.Fatalf("getsockopt: %v %v", err, gerr)
	}
	return n
}

// TestUDPBufferBurst: a tunnel UDP socket keeps a burst that arrives while
// its reader is stalled. With the 208 KiB default only ~92 datagrams of
// 1400 B fit (the hub's modem socket dropped 200, 2026-12-02); tuned, the
// buffer is 2 × min(UDPBuffer, rmem_max) without CAP_NET_ADMIN (the kernel
// doubles it) and 2 × UDPBuffer with it.
func TestUDPBufferBurst(t *testing.T) {
	wantRcv := 2 * min(UDPBuffer, sysctlInt(t, "rmem_max"))
	wantSnd := 2 * min(UDPBuffer, sysctlInt(t, "wmem_max"))
	burst := min(400, wantRcv*3/4/2400) // ~2.3 KB of buffer per datagram
	if burst <= 120 {
		t.Skipf("rmem_max %d is too small to show a larger buffer", wantRcv/2)
	}
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	tests := []struct {
		name string
		open func(t *testing.T) *net.UDPConn // the socket under test
	}{
		{"Dial udp://", func(t *testing.T) *net.UDPConn {
			ep := wire.Endpoint{Transport: wire.TransportUDP, Host: "127.0.0.1", Port: uint16(srv.LocalAddr().(*net.UDPAddr).Port)}
			c, err := Dialer{Lookup: localLookup}.Dial(context.Background(), ep)
			if err != nil {
				t.Fatal(err)
			}
			return c.(*udpConn).c
		}},
		{"TuneUDP on a listening socket", func(t *testing.T) *net.UDPConn {
			l, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			TuneUDP(l)
			return l
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rx := tc.open(t)
			defer func() { _ = rx.Close() }()
			if got := sockBuf(t, rx, unix.SO_RCVBUF); got < wantRcv {
				t.Errorf("SO_RCVBUF %d, want ≥ %d", got, wantRcv)
			}
			if got := sockBuf(t, rx, unix.SO_SNDBUF); got < wantSnd {
				t.Errorf("SO_SNDBUF %d, want ≥ %d", got, wantSnd)
			}
			to := rx.LocalAddr().(*net.UDPAddr)
			pkt := make([]byte, 1400)
			for range burst { // the reader is stalled: nothing reads yet
				if _, err := srv.WriteToUDP(pkt, to); err != nil {
					t.Fatal(err)
				}
			}
			got := 0
			buf := make([]byte, MaxPacket)
			for {
				_ = rx.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				if _, err := rx.Read(buf); err != nil {
					break
				}
				got++
			}
			if got != burst {
				t.Fatalf("kept %d of a %d-datagram burst", got, burst)
			}
		})
	}
}
