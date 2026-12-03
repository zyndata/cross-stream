package bond

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"
)

// TestSimFastPathNextToLTE: a 15 ms link (5G modem, wired or home Wi-Fi
// uplink near the server) next to two slower relays, 30 Mb/s offered. A
// ratio guard (3 × the best srtt) kept the relays guarded: a guarded path
// carries nothing, so its srtt stays at its idle RTT, above 0.8 × the limit,
// and the bond fell back to the fast path alone. With a fixed 140 ms margin
// on top, 110–120 ms relays with 20 ms jitter next to a short-buffer link
// were guarded by the first load spike and stayed guarded at their idle RTT
// (review #26 follow-up). All three paths must carry data, in order, with
// no guard flapping.
func TestSimFastPathNextToLTE(t *testing.T) {
	ms := time.Millisecond
	for _, tc := range []struct {
		name   string
		queue  time.Duration // fast link's buffer as drain time (0 = sim default 150 ms)
		r2, r3 time.Duration
		jitter time.Duration // of the relays
	}{
		{"55/70 ms, deep buffer", 0, 55 * ms, 70 * ms, 5 * ms},
		{"55/70 ms, short buffer", 10 * ms, 55 * ms, 70 * ms, 5 * ms}, // srtt stays near 15 ms under load
		{"110/120 ms, 20 ms jitter, short buffer", 10 * ms, 110 * ms, 120 * ms, 20 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			specs := []linkSpec{
				{mbps: 20, rtt: 15 * ms, jitter: 2 * ms, queue: tc.queue},
				{mbps: 8, rtt: tc.r2, jitter: tc.jitter},
				{mbps: 8, rtt: tc.r3, jitter: tc.jitter},
			}
			s, _ := warm(t, specs, 30, 5*time.Second)
			m := s.mark()
			flips := 0
			last := [2]bool{s.a.e.paths[2].guarded, s.a.e.paths[3].guarded}
			for range 100 {
				s.run(100 * time.Millisecond)
				for i, id := range []uint8{2, 3} {
					if g := s.a.e.paths[id].guarded; g != last[i] {
						flips, last[i] = flips+1, g
					}
				}
			}
			got, share := s.goodput(m), s.pathMbps(m)
			t.Logf("goodput %.2f Mb/s, per path %v, hold %v, guard flips %d", got, share, s.b.e.holdTime(s.now), flips)
			for _, p := range s.a.e.Stats().Paths {
				t.Logf("path %d: guarded %v btlbw %.2f Mb/s srtt %v min %v", p.ID, p.Guarded, float64(p.BtlBw)*8/1e6, p.SRTT, p.MinRTT)
				if p.Guarded {
					t.Errorf("path %d guarded at srtt %v", p.ID, p.SRTT)
				}
			}
			if flips > 0 {
				t.Errorf("relay guards flipped %d times in 10 s", flips)
			}
			for id := uint8(1); id <= 3; id++ {
				if share[id] < 3 {
					t.Errorf("path %d carried %.2f Mb/s, want ≥ 3", id, share[id])
				}
			}
			if got < 26 {
				t.Errorf("goodput %.2f Mb/s of 30 offered, want ≥ 26 (the fast path alone carries < 20)", got)
			}
			s.checkOrder()
		})
	}
}

// TestSimFastPathKeepsLightLoad: a 100 Mb/s 15 ms link next to two lossy
// 55/70 ms LTE relays that are far from it but not guarded. While the fast
// path has room they take nothing (overflow only): as normal paths they got
// a trickle of new data whenever the fast path waited for a pacing slot, and
// in-order delivery held the fast path's packets behind it (review #26
// follow-up: p99 one-way latency 10 → 21–23 ms at 2 Mb/s, 10–27 → 38–39 ms
// at 20 Mb/s).
func TestSimFastPathKeepsLightLoad(t *testing.T) {
	ms := time.Millisecond
	specs := []linkSpec{
		{mbps: 100, rtt: 15 * ms, jitter: 2 * ms},
		{mbps: 8, rtt: 55 * ms, jitter: 5 * ms, loss: 0.005},
		{mbps: 8, rtt: 70 * ms, jitter: 5 * ms, loss: 0.005},
	}
	for _, tc := range []struct {
		mbps   float64
		maxP99 time.Duration
	}{
		{2, 15 * ms},
		{20, 0}, // p99 varies with the fast path's PROBE_RTT: share only
	} {
		s := newSim(t, specs)
		s.run(time.Second)
		sent := map[uint64]time.Time{}
		var lat []time.Duration
		measure := false
		s.b.hook = func(pkt []byte) {
			if measure {
				lat = append(lat, s.now.Sub(sent[binary.BigEndian.Uint64(pkt)]))
			}
		}
		const size = 1000
		interval := time.Duration(float64(size) * 8 / (tc.mbps * 1e6) * float64(time.Second))
		var next func()
		next = func() {
			pkt := make([]byte, size)
			binary.BigEndian.PutUint64(pkt, s.idx)
			sent[s.idx] = s.now
			s.idx++
			s.a.e.Send(pkt)
			s.a.poke()
			s.at(s.now.Add(interval), next)
		}
		s.at(s.now, next)
		s.run(5 * time.Second)
		measure = true
		m := s.mark()
		s.run(15 * time.Second)
		slices.Sort(lat)
		p99 := lat[len(lat)*99/100]
		share := s.pathMbps(m)
		t.Logf("%v Mb/s: p99 %v, max %v, per path %v", tc.mbps, p99, lat[len(lat)-1], share)
		for _, id := range []uint8{2, 3} {
			if !s.a.e.paths[id].overflowOnly {
				t.Errorf("%v Mb/s: relay %d not overflow-only", tc.mbps, id)
			}
			if share[id] > 0.001 {
				t.Errorf("%v Mb/s: relay %d carried %.4f Mb/s while the fast path had room, want 0", tc.mbps, id, share[id])
			}
		}
		if tc.maxP99 > 0 && p99 > tc.maxP99 {
			t.Errorf("%v Mb/s: p99 latency %v, want ≤ %v", tc.mbps, p99, tc.maxP99)
		}
	}
}

// TestSimLossySlowPathNextToWired: one TCP flow over a 50 Mb/s 30 ms wired
// link next to a 2 Mb/s 150 ms relay with 1 % loss. As a normal path the
// relay got a trickle of the flow; its losses and its RTT held the flow's
// packets in the reorder buffer, and on some seeds the flow collapsed (review
// #26 follow-up: 18.0 and 15.1 Mb/s on seeds 3 and 8, 45–46 Mb/s with the
// relay guarded). Overflow-only, it must not cost the wired link's rate.
func TestSimLossySlowPathNextToWired(t *testing.T) {
	specs := []linkSpec{
		{mbps: 50, rtt: 30 * time.Millisecond, jitter: 2 * time.Millisecond},
		{mbps: 2, rtt: 150 * time.Millisecond, jitter: 10 * time.Millisecond, loss: 0.01},
	}
	for _, seed := range []uint64{3, 8} {
		s := newSimSeed(t, specs, seed)
		got, fs := tcpRun(s, 1, 45*time.Second)
		t.Logf("seed %d: %.2f Mb/s, losses %d, RTOs %d, skipped %d", seed, got, fs[0].losses, fs[0].rtos, s.b.e.Stats().Skipped)
		if got < 40 {
			t.Errorf("seed %d: TCP %.2f Mb/s, want ≥ 40 (the wired link alone gives ~46)", seed, got)
		}
	}
}
