package server

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/tun"
)

// bigPacket builds an IPv4 packet of size bytes (20-byte header, payload
// i&0xff) with the given protocol and flags/fragment offset field.
func bigPacket(src, dst string, proto uint8, size int, flags uint16) []byte {
	p := make([]byte, size)
	p[0] = 0x45
	binary.BigEndian.PutUint16(p[2:], uint16(size))
	binary.BigEndian.PutUint16(p[4:], 0x1234)
	binary.BigEndian.PutUint16(p[6:], flags)
	p[8], p[9] = 61, proto
	s, d := netip.MustParseAddr(src).As4(), netip.MustParseAddr(dst).As4()
	copy(p[12:], s[:])
	copy(p[16:], d[:])
	binary.BigEndian.PutUint16(p[10:], inetChecksum(p[:20]))
	for i := 20; i < size; i++ {
		p[i] = byte(i)
	}
	return p
}

func TestFragNeeded(t *testing.T) {
	const mtu = 1187
	tests := []struct {
		name    string
		pkt     []byte
		wantLen int // 0 = no ICMP
	}{
		{"udp DF", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1300, ipFlagDF), 576},
		{"tcp DF", bigPacket("192.0.2.10", "100.64.0.2", ProtoTCP, 1360, ipFlagDF), 576},
		{"short packet quoted whole", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 300, ipFlagDF), 328},
		{"first fragment", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1300, ipFlagDF|ipFlagMF), 576},
		{"icmp", bigPacket("192.0.2.10", "100.64.0.2", ProtoICMP, 1300, ipFlagDF), 0},
		{"later fragment", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1300, ipFlagDF|10), 0},
		{"source 0/8", bigPacket("0.1.2.3", "100.64.0.2", ProtoUDP, 1300, ipFlagDF), 0},
		{"source loopback", bigPacket("127.0.0.1", "100.64.0.2", ProtoUDP, 1300, ipFlagDF), 0},
		{"source multicast", bigPacket("224.0.0.5", "100.64.0.2", ProtoUDP, 1300, ipFlagDF), 0},
		{"source broadcast", bigPacket("255.255.255.255", "100.64.0.2", ProtoUDP, 1300, ipFlagDF), 0},
		{"too short", make([]byte, 19), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := make([]byte, 2000)
			for i := range buf {
				buf[i] = 0xee // stale bytes must not leak into the answer
			}
			b := fragNeeded(buf, tt.pkt, mtu)
			if tt.wantLen == 0 {
				if b != nil {
					t.Fatalf("got an ICMP of %d bytes, want none", len(b))
				}
				return
			}
			if len(b) != tt.wantLen {
				t.Fatalf("ICMP length %d, want %d", len(b), tt.wantLen)
			}
			if b[0] != 0x45 || b[9] != ProtoICMP || int(binary.BigEndian.Uint16(b[2:])) != len(b) ||
				binary.BigEndian.Uint16(b[6:]) != ipFlagDF || b[8] == 0 {
				t.Errorf("IP header % x", b[:20])
			}
			if inetChecksum(b[:20]) != 0 {
				t.Error("bad IP header checksum")
			}
			if !bytes.Equal(b[12:16], tt.pkt[16:20]) || !bytes.Equal(b[16:20], tt.pkt[12:16]) {
				t.Errorf("addresses %v -> %v, want the packet's reversed", b[12:16], b[16:20])
			}
			m := b[20:]
			if m[0] != 3 || m[1] != 4 || binary.BigEndian.Uint16(m[4:]) != 0 || binary.BigEndian.Uint16(m[6:]) != mtu {
				t.Errorf("ICMP header % x, want type 3 code 4 mtu %d", m[:8], mtu)
			}
			if inetChecksum(m) != 0 {
				t.Error("bad ICMP checksum")
			}
			if !bytes.Equal(m[8:], tt.pkt[:len(m)-8]) {
				t.Error("quoted bytes differ from the packet")
			}
		})
	}
}

// reassemble checks frags (each at most mtu bytes, a valid header copied from
// orig) and returns their data placed by offset, and the last one's MF.
func reassemble(t *testing.T, orig []byte, frags [][]byte, mtu int) (data []byte, lastMF bool) {
	t.Helper()
	off0 := int(binary.BigEndian.Uint16(orig[6:])&ipFragMask) * 8
	next := off0
	for i, f := range frags {
		if len(f) > mtu || len(f) <= 20 || int(binary.BigEndian.Uint16(f[2:])) != len(f) {
			t.Fatalf("fragment %d: %d bytes, total length %d, mtu %d", i, len(f), binary.BigEndian.Uint16(f[2:]), mtu)
		}
		if inetChecksum(f[:20]) != 0 {
			t.Errorf("fragment %d: bad header checksum", i)
		}
		if !bytes.Equal(f[:2], orig[:2]) || !bytes.Equal(f[4:6], orig[4:6]) || !bytes.Equal(f[8:10], orig[8:10]) ||
			!bytes.Equal(f[12:20], orig[12:20]) {
			t.Errorf("fragment %d: header % x does not match % x", i, f[:20], orig[:20])
		}
		ff := binary.BigEndian.Uint16(f[6:])
		if ff&ipFlagDF != 0 {
			t.Errorf("fragment %d: DF set", i)
		}
		if off := int(ff&ipFragMask) * 8; off != next {
			t.Errorf("fragment %d: offset %d, want %d", i, off, next)
		}
		mf := ff&ipFlagMF != 0
		if i < len(frags)-1 && (!mf || (len(f)-20)%8 != 0) {
			t.Errorf("fragment %d: MF %v, %d data bytes: want MF and a multiple of 8", i, mf, len(f)-20)
		}
		next += len(f) - 20
		data = append(data, f[20:]...)
		lastMF = mf
	}
	return data, lastMF
}

func TestFragmentIPv4(t *testing.T) {
	withOptions := bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1300, 0)
	withOptions[0] = 0x46
	tests := []struct {
		name  string
		pkt   []byte
		mtu   int
		count int // fragments; 0 = refused
	}{
		{"udp 1300 into 1187", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1300, 0), 1187, 2},
		{"udp 1360 into 1280", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1360, 0), 1280, 2},
		{"4000 into 1187", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 4000, 0), 1187, 4},
		{"first fragment", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1356, ipFlagMF), 1187, 2},
		{"middle fragment", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1356, ipFlagMF|167), 1187, 2},
		{"last fragment", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1300, 334), 1187, 2},
		{"exactly two pieces", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 20+2*1160, 0), 1187, 2},
		{"ip options", withOptions, 1187, 0},
		{"total length above the read", bigPacket("192.0.2.10", "100.64.0.2", ProtoUDP, 1300, 0)[:1250], 1187, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var frags [][]byte
			buf := make([]byte, 65535)
			ok := fragmentIPv4(tt.pkt, tt.mtu, buf, func(f []byte) { frags = append(frags, append([]byte(nil), f...)) })
			if tt.count == 0 {
				if ok || len(frags) > 0 {
					t.Fatalf("fragmented into %d (ok %v), want refused", len(frags), ok)
				}
				return
			}
			if !ok || len(frags) != tt.count {
				t.Fatalf("ok %v, %d fragments, want %d", ok, len(frags), tt.count)
			}
			data, lastMF := reassemble(t, tt.pkt, frags, tt.mtu)
			if !bytes.Equal(data, tt.pkt[20:]) {
				t.Error("reassembled data differs")
			}
			if want := binary.BigEndian.Uint16(tt.pkt[6:])&ipFlagMF != 0; lastMF != want {
				t.Errorf("last fragment MF %v, want the packet's %v", lastMF, want)
			}
		})
	}
}

// capTUN keeps the packets written to it (only Write is used).
type capTUN struct {
	tun.Device
	pkts [][]byte
}

func (c *capTUN) Write(p []byte) (int, error) {
	c.pkts = append(c.pkts, append([]byte(nil), p...))
	return len(p), nil
}

// DF packets above the tunnel MTU get ICMP answers, rate limited per source.
func TestOversizeICMPRateLimit(t *testing.T) {
	dev := &capTUN{}
	now := time.Unix(1_700_000_000, 0)
	s := &Server{o: Options{TUN: dev, Now: func() time.Time { return now }},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), icmpRate: newRateLimiter(pmtuICMPRate, pmtuICMPBurst, pmtuICMPSources)}
	scratch := make([]byte, 65535)
	burst := int(pmtuICMPBurst)
	steps := []struct {
		name    string
		src     string
		packets int
		after   time.Duration // clock step before the packets
		want    int
	}{
		{"burst from one source", "192.0.2.10", 3 * burst, 0, burst},
		{"another source", "198.51.100.7", 2, 0, 2},
		{"first source, same instant", "192.0.2.10", 1, 0, 0},
		{"first source, 1 s later", "192.0.2.10", 3 * burst, time.Second, int(pmtuICMPRate)},
	}
	total := 0
	for _, st := range steps {
		now = now.Add(st.after)
		before := len(dev.pkts)
		pkt := bigPacket(st.src, "100.64.0.2", ProtoUDP, 1300, ipFlagDF)
		for range st.packets {
			s.oversize(nil, pkt, 1187, scratch) // DF: the hub session is not used
		}
		got := dev.pkts[before:]
		if len(got) != st.want {
			t.Fatalf("%s: %d ICMP answers, want %d", st.name, len(got), st.want)
		}
		for _, p := range got {
			if p[9] != ProtoICMP || p[20] != 3 || p[21] != 4 || netip.AddrFrom4([4]byte(p[16:20])).String() != st.src {
				t.Fatalf("%s: unexpected packet % x", st.name, p[:28])
			}
		}
		total += st.want
	}
	if got := s.counters.pmtuICMP.Load(); got != uint64(total) {
		t.Errorf("counter %d, want %d", got, total)
	}
}
