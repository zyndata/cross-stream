package bond

import (
	"bytes"
	"cmp"
	"slices"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// relCover records which bytes of each stream arrived (stream id → flags).
type relCover map[uint32][]bool

func (c relCover) add(fs []wire.Frame) {
	for _, f := range fs {
		d, ok := f.(*wire.StreamData)
		if !ok {
			continue
		}
		b := c[d.StreamID]
		if need := int(d.Offset) + len(d.Data); need > len(b) {
			b = append(b, make([]bool, need-len(b))...)
		}
		for i := range d.Data {
			b[int(d.Offset)+i] = true
		}
		c[d.StreamID] = b
	}
}

// missing counts the bytes of want (stream id → length) that never arrived.
func (c relCover) missing(want map[uint32]int) int {
	m := 0
	for id, n := range want {
		b := c[id]
		for i := range n {
			if i >= len(b) || !b[i] {
				m++
			}
		}
	}
	return m
}

// sentCover collects the stream data the engine sent on all paths and the
// largest IP frame (reliable payload) among them.
func (te *testEngine) sentCover(t *testing.T) (relCover, int) {
	t.Helper()
	c, largest := relCover{}, 0
	for _, ds := range te.sent {
		for _, d := range ds {
			for _, f := range d {
				ip, ok := f.(*wire.IP)
				if !ok || !IsReliable(ip.Packet) {
					continue
				}
				fs, err := wire.ParseFrames(ip.Packet)
				if err != nil {
					t.Fatalf("sent payload: %v", err)
				}
				c.add(fs)
				largest = max(largest, len(ip.Packet))
			}
		}
	}
	return c, largest
}

func encodeFrames(t *testing.T, fs ...wire.Frame) []byte {
	t.Helper()
	var b []byte
	for _, f := range fs {
		var err error
		if b, err = wire.AppendFrame(b, f); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func TestSplitReliable(t *testing.T) {
	data := make([]byte, 1345)
	for i := range data {
		data[i] = byte(i * 7)
	}
	win := &wire.StreamWindow{StreamID: 9, MaxOffset: 1 << 20}
	tests := []struct {
		name   string
		b      []byte
		limit  int
		ok     bool
		parts  int
		others []wire.FrameType // frames other than STREAM_DATA, in order
	}{
		{"fits", encodeFrames(t, &wire.StreamData{StreamID: 3, Offset: 100, Data: data}), 1360, true, 1, nil},
		{"one data frame", encodeFrames(t, &wire.StreamData{StreamID: 3, Offset: 100, Data: data}), MinTunnelMTU, true, 2, nil},
		{"floor of a tiny limit", encodeFrames(t, &wire.StreamData{StreamID: 3, Offset: 100, Data: data}), 400, true, 4, nil},
		{"window then data", encodeFrames(t, win, &wire.StreamData{StreamID: 3, Offset: 0, Data: data}), MinTunnelMTU, true, 2,
			[]wire.FrameType{wire.FrameStreamWindow}},
		{"data then close", encodeFrames(t, &wire.StreamData{StreamID: 3, Data: data[:1180]}, &wire.StreamClose{StreamID: 3, FinalOffset: 1180}),
			MinTunnelMTU, true, 2, []wire.FrameType{wire.FrameStreamClose}},
		{"empty data frame after a full one", encodeFrames(t, &wire.StreamData{StreamID: 3, Data: data[:MinTunnelMTU-streamDataHeader]},
			&wire.StreamData{StreamID: 4, Offset: 7}), MinTunnelMTU, true, 2, nil},
		{"control frame too big", encodeFrames(t, &wire.Unknown{Type: 0x2F, Value: make([]byte, 600)}), 400, false, 0, nil},
		{"ip packet", tcpPacket(1300, 0x10), MinTunnelMTU, false, 0, nil},
		{"malformed", append([]byte{0x22, 0, 4}, make([]byte, 1300)...), MinTunnelMTU, false, 0, nil},
		{"limit below a frame header", encodeFrames(t, &wire.StreamData{StreamID: 3, Data: data}), streamDataHeader, false, 0, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts, ok := splitReliable(tt.b, tt.limit)
			if ok != tt.ok || len(parts) != tt.parts {
				t.Fatalf("ok %v, %d parts; want %v, %d", ok, len(parts), tt.ok, tt.parts)
			}
			if !ok {
				return
			}
			orig, err := wire.ParseFrames(tt.b)
			if err != nil {
				t.Fatal(err)
			}
			want, got := relCover{}, relCover{}
			want.add(orig)
			var others []wire.FrameType
			for _, b := range parts {
				if len(b) > tt.limit || !IsReliable(b) {
					t.Fatalf("part of %d bytes (limit %d), first byte %#x", len(b), tt.limit, b[0])
				}
				fs, err := wire.ParseFrames(b)
				if err != nil {
					t.Fatalf("part: %v", err)
				}
				for _, f := range fs {
					if d, isData := f.(*wire.StreamData); isData {
						base := slices.IndexFunc(orig, func(o wire.Frame) bool {
							od, ok := o.(*wire.StreamData)
							return ok && od.StreamID == d.StreamID
						})
						od := orig[base].(*wire.StreamData)
						if lo := d.Offset - od.Offset; !bytes.Equal(d.Data, od.Data[lo:lo+uint64(len(d.Data))]) {
							t.Fatalf("stream %d piece at %d carries the wrong bytes", d.StreamID, d.Offset)
						}
						continue
					}
					others = append(others, f.FrameType())
				}
				got.add(fs)
			}
			for id, w := range want {
				for i, need := range w {
					if need && (i >= len(got[id]) || !got[id][i]) {
						t.Fatalf("stream %d byte %d missing from the parts", id, i)
					}
				}
			}
			if !slices.Equal(others, tt.others) {
				t.Errorf("other frames %v, want %v", others, tt.others)
			}
		})
	}
}

// A reliable payload cut for a bigger path (1360 bytes, 1397 outer) that no
// live path can carry any more is re-chunked and sent: before it waited in
// the queue for good (reliable payloads are never dropped) and the PEP
// streams behind it stalled.
func TestRechunkQueuedReliable(t *testing.T) {
	tests := []struct {
		name    string
		mtus    []int // per path, 0 = not probed
		prio2   Priority
		dead2   bool
		rtt2    time.Duration // 200 ms: guarded; 100 ms: overflow only (far from 20 ms)
		wantMax int           // largest reliable payload sent
	}{
		{"small path", []int{MinPathMTU}, Normal, false, 0, MinTunnelMTU},
		{"unprobed path", []int{0}, Normal, false, 0, MinTunnelMTU},
		{"bigger path", []int{MinPathMTU, 1452}, Normal, false, 0, DefaultTunnelMTU},
		{"bigger path dead", []int{MinPathMTU, 1452}, Normal, true, 0, MinTunnelMTU},
		{"bigger path guarded", []int{MinPathMTU, 1452}, Normal, false, 200 * time.Millisecond, MinTunnelMTU},
		{"bigger path overflow only", []int{MinPathMTU, 1452}, Normal, false, 100 * time.Millisecond, MinTunnelMTU},
		{"bigger path is a backup", []int{MinPathMTU, 1452}, Backup, false, 0, MinTunnelMTU},
		{"1340 path", []int{1340}, Normal, false, 0, 1340 - IPOverhead},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rtts := []time.Duration{20 * time.Millisecond}
			if len(tt.mtus) > 1 {
				rtts = append(rtts, cmp.Or(tt.rtt2, 20*time.Millisecond))
			}
			te := newTestEngine(t, rtts...)
			te.e.SetAggregation(false)
			te.e.SetRedundancy(RedundancyOff)
			for i, m := range tt.mtus {
				te.e.paths[uint8(i+1)].mtu = m
			}
			if len(tt.mtus) > 1 {
				p2 := te.e.paths[2]
				p2.cfg.Priority = tt.prio2
				if tt.dead2 {
					p2.state = Dead
				}
			}
			te.e.Tick() // path guards
			want := map[uint32]int{}
			for id := range uint32(8) {
				data := make([]byte, DefaultTunnelMTU-streamDataHeader)
				if _, err := te.e.SendReliable(encodeFrames(t, &wire.StreamData{StreamID: id + 1, Data: data})); err != nil {
					t.Fatal(err)
				}
				want[id+1] = len(data)
			}
			for range 40 {
				te.now = te.now.Add(5 * time.Millisecond)
				te.e.Tick()
			}
			got, largest := te.sentCover(t)
			if m := got.missing(want); m > 0 {
				t.Fatalf("%d of %d stream bytes never sent, backlog %d B", m, 8*(DefaultTunnelMTU-streamDataHeader), te.e.ReliableBacklog())
			}
			if largest != tt.wantMax {
				t.Errorf("largest reliable payload %d, want %d", largest, tt.wantMax)
			}
			if b := te.e.ReliableBacklog(); b != 0 {
				t.Errorf("backlog %d B after everything was sent", b)
			}
		})
	}
}

// A reliable payload in flight on the only big path when it dies is
// re-chunked for the small path left. The first piece keeps the seq (the
// peer's reorder buffer gets no gap), the rest goes out with new seqs.
func TestRechunkReliableResend(t *testing.T) {
	te := newTestEngine(t, 20*time.Millisecond, 20*time.Millisecond)
	te.e.SetAggregation(false)
	te.e.SetRedundancy(RedundancyOff)
	te.e.paths[1].mtu = MinPathMTU
	data := make([]byte, DefaultTunnelMTU-streamDataHeader)
	if _, err := te.e.SendReliable(encodeFrames(t, &wire.StreamData{StreamID: 5, Offset: 4000, Data: data})); err != nil {
		t.Fatal(err)
	}
	if n, _ := te.ipFrames(2); n != 1 {
		t.Fatalf("%d payloads on the big path, want 1", n)
	}
	seq := te.sent[2][0][0].(*wire.IP).Seq
	te.sent = map[uint8][][]wire.Frame{}
	te.e.MarkDead(2)
	for range 20 {
		te.now = te.now.Add(5 * time.Millisecond)
		te.e.Tick()
	}
	got, largest := te.sentCover(t)
	if n, _ := te.ipFrames(2); n > 0 || largest > MinTunnelMTU {
		t.Errorf("%d payloads on the dead path, largest payload %d", n, largest)
	}
	c := got[5]
	if len(c) < 4000+len(data) || slices.Contains(c[4000:], false) {
		t.Fatalf("stream bytes 4000..%d not all re-sent", 4000+len(data))
	}
	var seqs []uint32
	for _, d := range te.sent[1] {
		for _, f := range d {
			if ip, ok := f.(*wire.IP); ok && IsReliable(ip.Packet) {
				seqs = append(seqs, ip.Seq)
			}
		}
	}
	if len(seqs) < 2 || seqs[0] != seq || seqs[1] == seq { // later ones: re-sends (no ACKs here)
		t.Errorf("re-sent seqs %v, want %d then a new one", seqs, seq)
	}
}

// pushChunks feeds n like the PEP pump: count payloads of one STREAM_DATA
// frame each (stream id = index + 1) cut at the tunnel MTU of the moment,
// waiting for Room while the backlog is full. want gets each stream's size.
func pushChunks(t *testing.T, s *sim, n *node, count int, want map[uint32]int) *int {
	sent, waiting := new(int), false
	var step func()
	step = func() {
		if waiting {
			select {
			case <-n.e.Room():
				waiting = false
			default:
				s.at(s.now.Add(time.Millisecond), step)
				return
			}
		}
		for *sent < count && !waiting {
			size := n.e.TunnelMTU() - streamDataHeader
			id := uint32(*sent + 1)
			full, err := n.e.SendReliable(encodeFrames(t, &wire.StreamData{StreamID: id, Data: make([]byte, size)}))
			if err != nil {
				t.Fatal(err)
			}
			want[id] = size
			*sent++
			n.poke()
			waiting = full
		}
		if *sent < count {
			s.at(s.now.Add(time.Millisecond), step)
		}
	}
	step()
	return sent
}

// PEP-like reliable traffic over one path that learned 1452 moves to a
// 464XLAT route; both sides re-probe the path (the hub and the server do it
// on the move), at once or after the route already dropped full-size
// datagrams for a while. The payloads queued and in flight then are too big
// for the route; every stream byte still arrives. Before, the reliable
// queue and the re-sends waited for a bigger path for good.
func TestSimReliableAfterMTUDrop(t *testing.T) {
	for _, late := range []time.Duration{0, 150 * time.Millisecond} {
		s := newSim(t, []linkSpec{{mbps: 20, rtt: 40 * time.Millisecond}})
		cover := relCover{}
		s.b.frames = cover.add
		s.run(2 * time.Second)
		const count = 1500
		want := map[uint32]int{}
		sent := pushChunks(t, s, s.a, count, want)
		s.run(300 * time.Millisecond)
		s.a.out[1].mtu, s.b.out[1].mtu = MinPathMTU, MinPathMTU
		s.run(late)
		for _, n := range []*node{s.a, s.b} {
			n.e.ReprobeMTU(1, 0)
			n.poke()
		}
		s.run(10 * time.Second)
		if *sent != count {
			t.Fatalf("reprobed after %v: pushed %d of %d payloads", late, *sent, count)
		}
		if m := cover.missing(want); m > 0 {
			t.Fatalf("reprobed after %v: %d stream bytes never arrived; backlog %d B, %d unacked",
				late, m, s.a.e.ReliableBacklog(), len(s.a.e.unacked))
		}
		if st := s.a.e.Stats(); st.Reliable != 0 || len(s.a.e.unacked) != 0 {
			t.Errorf("reprobed after %v: backlog %d B, %d unacked after the transfer", late, st.Reliable, len(s.a.e.unacked))
		}
		p := s.pathStats(s.a, 1)
		if p.MTU != MinPathMTU {
			t.Errorf("reprobed after %v: path MTU %d, want %d", late, p.MTU, MinPathMTU)
		}
		t.Logf("reprobed after %v: lost %d, re-sent %d", late, p.Lost, p.Retransmit)
	}
}
