package uplink

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"
)

// stunResponse builds a binding response with the given attributes.
func stunResponse(typ uint16, tid [12]byte, attrs ...[]byte) []byte {
	b := make([]byte, stunHeaderLen)
	binary.BigEndian.PutUint16(b[0:], typ)
	binary.BigEndian.PutUint32(b[4:], stunMagic)
	copy(b[8:], tid[:])
	for _, a := range attrs {
		b = append(b, a...)
	}
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)-stunHeaderLen))
	return b
}

// addrAttr is a (XOR-)MAPPED-ADDRESS attribute for an IPv4 address.
func addrAttr(typ uint16, ip string, xor bool) []byte {
	a := netip.MustParseAddr(ip).As4()
	v := binary.BigEndian.Uint32(a[:])
	port := uint16(40000)
	if xor {
		v ^= stunMagic
		port ^= stunMagic >> 16
	}
	b := []byte{0, 0, 0, 8, 0, 0x01, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(b[0:], typ)
	binary.BigEndian.PutUint16(b[6:], port)
	binary.BigEndian.PutUint32(b[8:], v)
	return b
}

func TestParseBindingResponse(t *testing.T) {
	tid := [12]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	other := [12]byte{9}
	software := []byte{0x80, 0x22, 0, 5, 'x', 's', '1', '2', '3', 0, 0, 0} // padded to 8
	v6 := []byte{0, 0x20, 0, 20, 0, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	tests := []struct {
		name string
		b    []byte
		tid  [12]byte
		want string // "" = error
	}{
		{"xor mapped", stunResponse(stunBindingSuccess, tid, addrAttr(stunXORMappedAddr, "83.4.56.209", true)), tid, "83.4.56.209"},
		{"after a padded attribute", stunResponse(stunBindingSuccess, tid, software, addrAttr(stunXORMappedAddr, "46.134.178.232", true)), tid, "46.134.178.232"},
		{"xor wins over mapped", stunResponse(stunBindingSuccess, tid, addrAttr(stunMappedAddr, "192.0.2.1", false),
			addrAttr(stunXORMappedAddr, "198.51.100.7", true)), tid, "198.51.100.7"},
		{"mapped only (old server)", stunResponse(stunBindingSuccess, tid, addrAttr(stunMappedAddr, "192.0.2.1", false)), tid, "192.0.2.1"},
		{"ipv6 only", stunResponse(stunBindingSuccess, tid, v6), tid, ""},
		{"other transaction", stunResponse(stunBindingSuccess, other, addrAttr(stunXORMappedAddr, "192.0.2.1", true)), tid, ""},
		{"error response", stunResponse(0x0111, tid, addrAttr(stunXORMappedAddr, "192.0.2.1", true)), tid, ""},
		{"short", []byte{1, 1, 0}, tid, ""},
		{"length past the end", stunResponse(stunBindingSuccess, tid, addrAttr(stunXORMappedAddr, "192.0.2.1", true))[:28], tid, ""},
		{"attribute past the end", stunResponse(stunBindingSuccess, tid, []byte{0, 0x20, 0, 40, 0, 1}), tid, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := ParseBindingResponse(tt.b, tt.tid)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("got %s, want an error", a)
				}
				return
			}
			if err != nil || a.String() != tt.want {
				t.Fatalf("got %s %v, want %s", a, err, tt.want)
			}
		})
	}
}

func TestPublicIP(t *testing.T) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	go func() { // drops the first request (resend), answers the second
		buf := make([]byte, 1500)
		for i := 0; ; i++ {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if i == 0 || n != stunHeaderLen || binary.BigEndian.Uint16(buf) != stunBindingRequest {
				continue
			}
			tid := [12]byte(buf[8:20])
			_, _ = pc.WriteTo(stunResponse(stunBindingSuccess, [12]byte{0xff}, addrAttr(stunXORMappedAddr, "192.0.2.9", true)), from)
			_, _ = pc.WriteTo(stunResponse(stunBindingSuccess, tid, addrAttr(stunXORMappedAddr, "203.0.113.5", true)), from)
		}
	}()
	a, err := PublicIP(context.Background(), pc.LocalAddr().String(), nil)
	if err != nil || a != netip.MustParseAddr("203.0.113.5") {
		t.Fatalf("PublicIP = %s %v", a, err)
	}

	// No answer: an error within the timeout, sooner when ctx ends.
	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if a, err := PublicIP(ctx, silent.LocalAddr().String(), nil); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("silent server: %s %v after %s", a, err, time.Since(start))
	}
}
