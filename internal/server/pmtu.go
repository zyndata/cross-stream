package server

import (
	"encoding/binary"
	"net/netip"
)

// Downlink packets that no live path of a hub can carry (above
// bond.Engine.CachedIPLimit: the largest probed path MTU less the bond
// overhead, capped at the tunnel MTU). The server TUN keeps one MTU for
// every hub, so the kernel lets such packets through; the server then acts
// as the router in front of the smaller link (RFC 791, RFC 1191). A packet
// that only the bigger of mixed paths carries, or that waits for a path's
// first probes, still goes to the bond whole.
const (
	// ICMP "fragmentation needed" messages per second (and burst) per
	// source address they go to.
	pmtuICMPRate    = 10.0
	pmtuICMPBurst   = 10.0
	pmtuICMPSources = 4096 // tracked source addresses

	// icmpQuoteMax is how much of the packet an ICMP error quotes: as much
	// as fits a 576-byte datagram (RFC 1812 4.3.2.3).
	icmpQuoteMax = 576 - 20 - 8

	ipFlagDF   = 0x4000
	ipFlagMF   = 0x2000
	ipFragMask = 0x1fff // fragment offset, in 8-byte units
)

// oversize handles a downlink IPv4 packet longer than the hub's IP limit
// mtu. With DF set it is dropped and its source gets an ICMP "fragmentation
// needed" with mtu (rate limited); without DF it goes to the hub in
// fragments of at most mtu bytes. scratch holds at least mtu bytes.
func (s *Server) oversize(hs *hubSession, pkt []byte, mtu int, scratch []byte) {
	if binary.BigEndian.Uint16(pkt[6:])&ipFlagDF == 0 {
		if fragmentIPv4(pkt, mtu, scratch, hs.sess.SendIP) {
			s.counters.fragmented.Add(1)
			return
		}
		// IP options (rare): the bond carries the packet whole on a path
		// big enough, or drops it, as before.
		hs.sess.SendIP(pkt)
		return
	}
	icmp := fragNeeded(scratch, pkt, mtu)
	if icmp == nil || !s.icmpRate.Allow(srcAddr(pkt), s.o.Now()) {
		return
	}
	if _, err := s.o.TUN.Write(icmp); err != nil {
		s.log.Debug("tun write", "err", err)
		return
	}
	s.counters.pmtuICMP.Add(1)
}

// fragNeeded builds in buf (at least 576 bytes) the ICMP "fragmentation
// needed" (type 3 code 4) with next-hop MTU mtu that answers pkt, an IPv4
// packet with DF that does not fit: from pkt's destination (a hub address:
// the server's own address as a source would be a martian on its TUN) to
// pkt's source. Conntrack sees it as related to pkt's flow and NATs it like
// the flow. It returns nil for packets that never get an ICMP error: ICMP
// itself (no ICMP answers ICMP), fragments other than the first and sources
// that are not a unicast host (RFC 1812 4.3.2.7).
func fragNeeded(buf, pkt []byte, mtu int) []byte {
	if len(pkt) < 20 {
		return nil
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl || pkt[9] == ProtoICMP ||
		binary.BigEndian.Uint16(pkt[6:])&ipFragMask != 0 {
		return nil
	}
	if a := pkt[12]; a == 0 || a == 127 || a >= 224 { // "this" network, loopback, multicast, reserved
		return nil
	}
	q := min(len(pkt), icmpQuoteMax)
	b := buf[:20+8+q]
	b[0], b[1] = 0x45, 0xc0 // precedence "internetwork control", as Linux
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)))
	binary.BigEndian.PutUint16(b[4:], 0)        // id: an atomic datagram (RFC 6864)
	binary.BigEndian.PutUint16(b[6:], ipFlagDF) // never fragmented
	b[8], b[9] = 64, ProtoICMP
	copy(b[12:16], pkt[16:20])
	copy(b[16:20], pkt[12:16])
	binary.BigEndian.PutUint16(b[10:], 0)
	binary.BigEndian.PutUint16(b[10:], inetChecksum(b[:20]))
	m := b[20:]
	m[0], m[1] = 3, 4 // destination unreachable, fragmentation needed and DF set
	binary.BigEndian.PutUint16(m[2:], 0)
	binary.BigEndian.PutUint16(m[4:], 0)
	binary.BigEndian.PutUint16(m[6:], uint16(mtu))
	copy(m[8:], pkt[:q])
	binary.BigEndian.PutUint16(m[2:], inetChecksum(m))
	return b
}

// fragmentIPv4 splits pkt, an IPv4 packet without DF, into fragments of at
// most mtu bytes (RFC 791), built one at a time in buf and passed to send,
// which must copy them. A fragment is fragmented again (offsets add up, the
// last piece keeps its MF). It returns false without sending anything for a
// packet with IP options (only some of them go into later fragments) or a
// bad header.
func fragmentIPv4(pkt []byte, mtu int, buf []byte, send func([]byte)) bool {
	if len(pkt) < 20 || pkt[0] != 0x45 {
		return false
	}
	total := int(binary.BigEndian.Uint16(pkt[2:]))
	per := (mtu - 20) &^ 7
	if total <= 20 || total > len(pkt) || per <= 0 || len(buf) < 20+per {
		return false
	}
	data := pkt[20:total]
	ff := binary.BigEndian.Uint16(pkt[6:])
	off0, lastMF := int(ff&ipFragMask), ff&ipFlagMF
	for o := 0; o < len(data); o += per {
		end := min(o+per, len(data))
		f := buf[:20+end-o]
		copy(f, pkt[:20])
		copy(f[20:], data[o:end])
		binary.BigEndian.PutUint16(f[2:], uint16(len(f)))
		flags := uint16(off0+o/8) & ipFragMask
		if end < len(data) {
			flags |= ipFlagMF
		} else {
			flags |= lastMF
		}
		binary.BigEndian.PutUint16(f[6:], flags)
		binary.BigEndian.PutUint16(f[10:], 0)
		binary.BigEndian.PutUint16(f[10:], inetChecksum(f[:20]))
		send(f)
	}
	return true
}

// srcAddr is the source address of an IPv4 packet (at least 20 bytes).
func srcAddr(pkt []byte) netip.Addr { return netip.AddrFrom4([4]byte(pkt[12:16])) }

// inetChecksum is the Internet checksum of b (RFC 1071).
func inetChecksum(b []byte) uint16 {
	var sum uint32
	for ; len(b) >= 2; b = b[2:] {
		sum += uint32(b[0])<<8 | uint32(b[1])
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
