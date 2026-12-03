package server_test

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/hub"
	"github.com/zyndata/cross-stream/internal/server"
)

// bigIPv4 builds an IPv4 packet of size bytes from src to dst; flags is the
// flags/fragment offset field, the payload carries tag and then i&0xff.
func bigIPv4(src, dst netip.Addr, proto uint8, size int, flags uint16, tag byte) []byte {
	p := make([]byte, size)
	p[0] = 0x45
	binary.BigEndian.PutUint16(p[2:], uint16(size))
	binary.BigEndian.PutUint16(p[4:], 0x4242)
	binary.BigEndian.PutUint16(p[6:], flags)
	p[8], p[9] = 64, proto
	s, d := src.As4(), dst.As4()
	copy(p[12:], s[:])
	copy(p[16:], d[:])
	for i := 20; i < size; i++ {
		p[i] = byte(i)
	}
	p[28] = tag
	return p
}

// fragNeededFor waits for an ICMP "fragmentation needed" quoting a packet
// with tag and returns its next-hop MTU (0 = none).
func fragNeededFor(t *testing.T, ch <-chan []byte, tag byte, within time.Duration) (mtu int, icmp []byte) {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case p := <-ch:
			if len(p) >= 20+8+29 && p[9] == server.ProtoICMP && p[20] == 3 && p[21] == 4 && p[28+28] == tag {
				return int(binary.BigEndian.Uint16(p[26:])), p
			}
		case <-deadline:
			return 0, nil
		}
	}
}

// A downlink packet that no path of the hub can carry (here above the
// configured tunnel MTU 1280: the loopback path carries more) is not sent
// whole: with DF its source gets
// an ICMP "fragmentation needed" back through the TUN; without DF the hub
// gets it in fragments; ICMP never gets an ICMP answer.
func TestDownlinkAboveTunnelMTU(t *testing.T) {
	const tunnelMTU = 1280
	e := startServerWith(t, func(o *server.Options) { o.Config.MTU = tunnelMTU })
	res, err := e.ctl.Enroll(e.ctx, "pmtu")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := e.enrollHub(t, res.Code)
	if err != nil {
		t.Fatal(err)
	}
	en, _ := hub.LoadEnrollment(dir)
	hubIP := netip.MustParseAddr(en.TunnelIP)
	app, appIn, _, cancel := connect(t, e, dir)
	defer cancel()
	var up []byte
	for i := 0; i < 50 && up == nil; i++ {
		_, _ = app.Write(ipv4(hubIP, origin, 1))
		up = readTag(t, e.inet, 1, 100*time.Millisecond)
	}
	if up == nil {
		t.Fatal("session never came up")
	}

	// DF: an ICMP answer with the tunnel MTU (also while the server still
	// probes the path), from the hub address to the source.
	df := bigIPv4(origin, hubIP, server.ProtoUDP, 1300, 0x4000, 0xd1)
	var mtu int
	var icmp []byte
	for i := 0; i < 40 && mtu != tunnelMTU; i++ {
		if _, err := e.origin.Write(df); err != nil {
			t.Fatal(err)
		}
		mtu, icmp = fragNeededFor(t, e.inet, 0xd1, 100*time.Millisecond)
	}
	if mtu != tunnelMTU {
		t.Fatalf("DF packet: ICMP next-hop MTU %d, want %d", mtu, tunnelMTU)
	}
	if netip.AddrFrom4([4]byte(icmp[12:16])) != hubIP || netip.AddrFrom4([4]byte(icmp[16:20])) != origin ||
		!bytes.Equal(icmp[28:], df[:len(icmp)-28]) {
		t.Fatalf("ICMP % x", icmp[:56])
	}

	// No DF: the hub gets the packet in fragments of at most the tunnel MTU.
	plain := bigIPv4(origin, hubIP, server.ProtoUDP, 1300, 0, 0xd2)
	if _, err := e.origin.Write(plain); err != nil {
		t.Fatal(err)
	}
	var frags [][]byte
	data := make([]byte, 0, len(plain)-20)
	deadline := time.After(2 * time.Second)
	for len(data) < len(plain)-20 {
		select {
		case p := <-appIn:
			if len(p) < 20 || binary.BigEndian.Uint16(p[4:]) != 0x4242 {
				continue
			}
			if len(p) == len(plain) {
				t.Fatal("hub got the packet whole")
			}
			if len(p) > tunnelMTU || int(binary.BigEndian.Uint16(p[6:])&0x1fff)*8 != len(data) {
				t.Fatalf("fragment of %d bytes at offset %d, %d bytes so far", len(p),
					int(binary.BigEndian.Uint16(p[6:])&0x1fff)*8, len(data))
			}
			frags = append(frags, p)
			data = append(data, p[20:]...)
		case <-deadline:
			t.Fatalf("hub got %d of %d bytes in %d fragments", len(data), len(plain)-20, len(frags))
		}
	}
	if len(frags) != 2 || binary.BigEndian.Uint16(frags[0][6:])&0x2000 == 0 || binary.BigEndian.Uint16(frags[1][6:])&0x2000 != 0 {
		t.Errorf("%d fragments, MF flags wrong", len(frags))
	}
	if !bytes.Equal(data, plain[20:]) {
		t.Error("reassembled data differs")
	}

	// ICMP with DF: dropped without an answer, and not sent to the hub.
	ping := bigIPv4(origin, hubIP, server.ProtoICMP, 1300, 0x4000, 0xd3)
	if _, err := e.origin.Write(ping); err != nil {
		t.Fatal(err)
	}
	if mtu, _ := fragNeededFor(t, e.inet, 0xd3, 300*time.Millisecond); mtu != 0 {
		t.Error("ICMP answered with ICMP")
	}
	for len(appIn) > 0 {
		if p := <-appIn; len(p) >= 29 && (p[28] == 0xd1 || p[28] == 0xd3) {
			t.Fatalf("hub got the DF packet with tag %#x", p[28])
		}
	}
}
