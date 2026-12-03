package relay

import (
	"context"
	"net"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zyndata/cross-stream/internal/crypto"
)

// TestControlSocketUserTimeout: the control socket to the hub carries
// TCP_USER_TIMEOUT (stats every second keep keepalive from probing, so
// without it a silent hub is noticed only after tcp_retries2, ~15 min);
// server sockets over cellular keep the kernel default.
func TestControlSocketUserTimeout(t *testing.T) {
	key, err := crypto.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Config{Key: key, Hub: newFakeHub(t).payload(), Name: "anna"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	tests := []struct {
		name string
		d    *net.Dialer
		want time.Duration
	}{
		{"control socket to the hub", r.controlDialer(), ControlUserTimeout},
		{"server socket over cellular", &net.Dialer{Control: bindFunc(NoBinder{}, NetCellular, false)}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, err := tc.d.DialContext(ctx, "tcp4", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			if got := tcpUserTimeout(t, c.(*net.TCPConn)); got != tc.want {
				t.Fatalf("TCP_USER_TIMEOUT %v, want %v", got, tc.want)
			}
		})
	}
}

func tcpUserTimeout(t *testing.T, c syscall.Conn) time.Duration {
	t.Helper()
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var ms int
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		ms, gerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	}); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatal(gerr)
	}
	return time.Duration(ms) * time.Millisecond
}
