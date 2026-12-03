package bond

import (
	"net/netip"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

func TestControlOnly(t *testing.T) {
	open := &wire.StreamOpen{StreamID: 1, Dst: netip.MustParseAddrPort("192.0.2.1:443")}
	result := &wire.StreamOpenResult{StreamID: 1, Code: wire.OpenOK}
	win := &wire.StreamWindow{StreamID: 1, MaxOffset: 256 << 10}
	reset := &wire.StreamReset{StreamID: 1, Code: 1}
	data := &wire.StreamData{StreamID: 1, Data: []byte("abc")}
	closeF := &wire.StreamClose{StreamID: 1, FinalOffset: 3}
	var wins []wire.Frame
	for range SmallPacket/15 + 1 {
		wins = append(wins, win)
	}
	tests := []struct {
		name string
		b    []byte
		want bool
	}{
		{"open + window", encodeFrames(t, open, win), true},
		{"open result + window", encodeFrames(t, result, win), true},
		{"window", encodeFrames(t, win), true},
		{"reset stays behind its data", encodeFrames(t, reset), false},
		{"window + reset", encodeFrames(t, win, reset), false},
		{"data", encodeFrames(t, data), false},
		{"close stays behind its data", encodeFrames(t, closeF), false},
		{"window + data", encodeFrames(t, win, data), false},
		{"unknown stream frame", encodeFrames(t, &wire.Unknown{Type: 0x26, Value: []byte{1}}), false},
		{"truncated", encodeFrames(t, win)[:10], false},
		{"too big", encodeFrames(t, wins...), false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		if got := controlOnly(tt.b); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// reliableSent lists the reliable payloads sent on path id, in order.
func (te *testEngine) reliableSent(id uint8) [][]byte {
	var out [][]byte
	for _, d := range te.sent[id] {
		for _, f := range d {
			if ip, ok := f.(*wire.IP); ok && IsReliable(ip.Packet) {
				out = append(out, ip.Packet)
			}
		}
	}
	return out
}

// A PEP control payload (OPEN, OPEN_RESULT, WINDOW) gets a copy on a
// second path, like a TCP SYN in packet mode; stream data keeps one copy.
func TestReliableControlTwinned(t *testing.T) {
	ctl := encodeFrames(t, &wire.StreamOpenResult{StreamID: 9, Code: wire.OpenOK}, &wire.StreamWindow{StreamID: 9, MaxOffset: 256 << 10})
	tests := []struct {
		name string
		b    []byte
		want int
	}{
		{"control", ctl, 2},
		{"stream data", relPayload(t, 0, 1200), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 20*time.Millisecond, 30*time.Millisecond)
			te.e.SetAggregation(false)
			te.e.SetRedundancy(RedundancyOff)
			if _, err := te.e.SendReliable(tt.b); err != nil {
				t.Fatal(err)
			}
			if got := len(te.reliableSent(1)) + len(te.reliableSent(2)); got != tt.want {
				t.Errorf("sent %d copies, want %d", got, tt.want)
			}
		})
	}
}

// A control payload sent while stream data waits for in-flight room goes
// out before that data (at once here: it fits the room a full-size payload
// does not); before, it waited behind every queued data payload. A RESET
// stays in the reliable queue: ahead of its stream's data (queued or in
// flight), the peer would drop what the origin sent before the reset.
func TestReliableControlOvertakesData(t *testing.T) {
	tests := []struct {
		name  string
		ctl   wire.Frame
		ahead bool
	}{
		{"window", &wire.StreamWindow{StreamID: 9, MaxOffset: 512 << 10}, true},
		{"reset of another stream", &wire.StreamReset{StreamID: 9}, false},
		{"reset of the queued stream", &wire.StreamReset{StreamID: 1}, false}, // relPayload is stream 1
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEngine(t, 20*time.Millisecond)
			te.e.SetAggregation(false)
			for i := range 30 {
				if _, err := te.e.SendReliable(relPayload(t, uint64(i), 1200)); err != nil {
					t.Fatal(err)
				}
			}
			for range 20 { // the in-flight cap fills (no ACKs yet)
				te.now = te.now.Add(time.Millisecond)
				te.e.Tick()
			}
			sent := te.reliableSent(1)
			if te.e.ReliableBacklog() == 0 || len(sent) == 0 {
				t.Fatalf("%d payloads sent, backlog %d B: want some of both", len(sent), te.e.ReliableBacklog())
			}
			first := te.sent[1][0][0].(*wire.IP).Seq
			if _, err := te.e.SendReliable(encodeFrames(t, tt.ctl)); err != nil {
				t.Fatal(err)
			}
			te.now = te.now.Add(time.Millisecond)
			te.e.Receive(1, 60, []wire.Frame{&wire.Ack{Largest: first}}) // room for one more
			te.e.Tick()
			after := te.reliableSent(1)[len(sent):]
			if got := len(after) > 0 && controlOnly(after[0]); got != tt.ahead {
				t.Errorf("%d payloads sent after the ACK, the first the control payload: %v, want %v", len(after), got, tt.ahead)
			}
		})
	}
}

// A PEP download keeps the reliable backlog at ReliableBacklogMax. A new
// stream's OPEN_RESULT + WINDOW sent then arrives about one trip later, not
// after the backlog (5 Mb/s: ~0.5 s before; review 2026-12-03 #22).
func TestSimReliableControlSkipsBacklog(t *testing.T) {
	const ctlID = 1 << 31
	for _, mbps := range []float64{2.5, 5} { // per link, two links
		s := newSim(t, []linkSpec{{mbps: mbps, rtt: 40 * time.Millisecond}, {mbps: mbps, rtt: 50 * time.Millisecond}})
		var arrived time.Time
		s.b.frames = func(fs []wire.Frame) {
			for _, f := range fs {
				if r, ok := f.(*wire.StreamOpenResult); ok && r.StreamID == ctlID && arrived.IsZero() {
					arrived = s.now
				}
			}
		}
		s.run(time.Second)
		pushChunks(t, s, s.a, 1<<20, map[uint32]int{})
		s.run(3 * time.Second)
		if b := s.a.e.ReliableBacklog(); b < ReliableBacklogMax*3/4 {
			t.Fatalf("%v Mb/s: backlog %d B, want about %d", 2*mbps, b, ReliableBacklogMax)
		}
		sentAt := s.now
		ctl := encodeFrames(t, &wire.StreamOpenResult{StreamID: ctlID, Code: wire.OpenOK}, &wire.StreamWindow{StreamID: ctlID, MaxOffset: 256 << 10})
		if _, err := s.a.e.SendReliable(ctl); err != nil {
			t.Fatal(err)
		}
		s.a.poke()
		s.run(2 * time.Second)
		if arrived.IsZero() {
			t.Fatalf("%v Mb/s: control payload never arrived", 2*mbps)
		}
		d := arrived.Sub(sentAt)
		t.Logf("%v Mb/s: control payload after %v", 2*mbps, d)
		if d > 150*time.Millisecond {
			t.Errorf("%v Mb/s: control payload took %v behind the backlog, want about one trip", 2*mbps, d)
		}
	}
}
