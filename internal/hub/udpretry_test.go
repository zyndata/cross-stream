package hub

import (
	"testing"
	"time"
)

// TestEndpointStepUDPRetry: a path that fell back to TCP tries UDP again
// after udpRetryFirst of working (udpRetryAfterMove after a fallback move
// while another path worked), only while another path works or when it is
// the only path, keeps UDP once it worked for udpRetryConfirm, and goes back
// to TCP with a doubled gap when UDP is still dead. A try that cannot run
// keeps its time.
func TestEndpointStepUDPRetry(t *testing.T) {
	const udp, tcp = "udp://192.0.2.1:51900", "tcp://192.0.2.1:51900"
	eps := []string{udp, tcp}
	const wait = 5 * time.Second
	t0 := time.Unix(1_700_000_000, 0)
	type ev struct {
		at         time.Duration
		working    bool
		otherWorks bool
		wantMoved  bool
		wantEP     string
	}
	tests := []struct {
		name    string
		alone   bool // the hub's only path
		steps   []ev
		wantGap time.Duration
	}{
		{"dead UDP falls back to TCP", false, []ev{
			{0, false, true, false, udp},
			{4 * time.Second, false, true, false, udp},
			{5 * time.Second, false, true, true, tcp},
		}, udpRetryAfterMove},
		{"UDP works again after the retry", false, []ev{
			{0, true, true, false, tcp},
			{udpRetryFirst - time.Second, true, true, false, tcp},
			{udpRetryFirst, true, true, true, udp},
			{udpRetryFirst + 2*time.Second, true, true, false, udp},
			{udpRetryFirst + udpRetryConfirm, true, true, false, udp},
			{udpRetryFirst + udpRetryConfirm + time.Hour, true, true, false, udp}, // stays on UDP
		}, 0},
		{"UDP still dead: back to TCP, gap doubles", false, []ev{
			{0, true, true, false, tcp},
			{udpRetryFirst, true, true, true, udp},
			{udpRetryFirst + time.Second, false, true, false, udp},
			{udpRetryFirst + time.Second + wait, false, true, true, tcp},
			{udpRetryFirst + time.Minute, true, true, false, tcp},
			{udpRetryFirst + 2*udpRetryFirst, true, true, false, tcp},
			{udpRetryFirst + time.Second + wait + 2*udpRetryFirst, true, true, true, udp},
		}, 2 * udpRetryFirst},
		{"no other working path: the try waits for one", false, []ev{
			{0, true, false, false, tcp},
			{udpRetryFirst, true, false, false, tcp},
			{3 * udpRetryFirst, true, false, false, tcp},
			{3*udpRetryFirst + time.Second, true, true, true, udp}, // before: a new 10 min from here
		}, 0},
		{"a one-tick gap keeps the countdown", false, []ev{
			{0, true, true, false, tcp},
			{9 * time.Minute, true, false, false, tcp},
			{udpRetryFirst, true, true, true, udp}, // before: at 19 min
		}, 0},
		{"only path: tries after udpRetryFirst", true, []ev{
			{0, true, false, false, tcp},
			{udpRetryFirst - time.Second, true, false, false, tcp},
			{udpRetryFirst, true, false, true, udp}, // before: never
		}, 0},
		{"only path moved: first try after udpRetryFirst", true, []ev{
			{0, false, false, false, udp},
			{3 * wait, false, false, true, tcp},
			{3*wait + time.Second, true, false, false, tcp},
			{3*wait + time.Second + udpRetryAfterMove, true, false, false, tcp},
			{3*wait + time.Second + udpRetryFirst, true, false, true, udp},
		}, 0},
		{"moved off a dead link: short first try", false, []ev{
			{0, false, true, false, udp},
			{wait, false, true, true, tcp},
			{wait + time.Second, true, true, false, tcp},
			{wait + time.Second + udpRetryAfterMove - time.Second, true, true, false, tcp},
			{wait + time.Second + udpRetryAfterMove, true, true, true, udp}, // before: after 10 min
			{wait + time.Second + udpRetryAfterMove + udpRetryConfirm, true, true, false, udp},
		}, udpRetryAfterMove}, // kept until UDP held udpRetryFirst
		{"short try fails: the gap doubles from it", false, []ev{
			{0, false, true, false, udp},
			{wait, false, true, true, tcp},
			{wait + time.Second, true, true, false, tcp},
			{wait + time.Second + udpRetryAfterMove, true, true, true, udp},
			{wait + 2*time.Second + udpRetryAfterMove, false, true, false, udp},
			{2*wait + 2*time.Second + udpRetryAfterMove, false, true, true, tcp},
			{2*wait + 3*time.Second + udpRetryAfterMove, true, true, false, tcp},
			{2*wait + 2*time.Second + 3*udpRetryAfterMove, true, true, true, udp},
		}, 2 * udpRetryAfterMove},
		{"working on UDP clears the backoff", false, []ev{
			{0, true, true, false, tcp},
			{udpRetryFirst, true, true, true, udp},
			{udpRetryFirst + time.Second, false, true, false, udp},
			{udpRetryFirst + time.Second + wait, false, true, true, tcp},
			{udpRetryFirst + 2*time.Second + wait, true, true, false, tcp},
			{udpRetryFirst + time.Minute, false, true, false, tcp}, // TCP dies too
			{udpRetryFirst + time.Minute + wait, false, true, true, udp},
			{udpRetryFirst + time.Minute + wait + time.Second, true, true, false, udp},
		}, 0},
		// A carrier that cuts long UDP flows: UDP passes the 15-s check and
		// fails a minute later. Before, the confirmed try cleared the
		// backoff and the path cycled TCP → UDP about every 1.5 min.
		{"UDP fails soon after a confirmed try: the gap doubles", false, []ev{
			{0, false, true, false, udp},
			{wait, false, true, true, tcp},
			{wait + time.Second, true, true, false, tcp},
			{wait + time.Second + udpRetryAfterMove, true, true, true, udp},
			{wait + time.Second + udpRetryAfterMove + udpRetryConfirm, true, true, false, udp},
			{wait + time.Second + udpRetryAfterMove + time.Minute, false, true, false, udp},
			{2*wait + time.Second + udpRetryAfterMove + time.Minute, false, true, true, tcp},
			{2*wait + 2*time.Second + udpRetryAfterMove + time.Minute, true, true, false, tcp},
			{2*wait + 2*time.Second + 2*udpRetryAfterMove + time.Minute, true, true, false, tcp}, // before: the next try
			{2*wait + 2*time.Second + 3*udpRetryAfterMove + time.Minute, true, true, true, udp},
		}, 2 * udpRetryAfterMove},
		{"UDP held udpRetryFirst after a try: the backoff clears", false, []ev{
			{0, false, true, false, udp},
			{wait, false, true, true, tcp},
			{wait + time.Second, true, true, false, tcp},
			{wait + time.Second + udpRetryAfterMove, true, true, true, udp},
			{wait + time.Second + udpRetryAfterMove + udpRetryConfirm, true, true, false, udp},
			{wait + time.Second + udpRetryAfterMove + udpRetryFirst, true, true, false, udp},
			{wait + 2*time.Second + udpRetryAfterMove + udpRetryFirst, false, true, false, udp},
			{2*wait + 2*time.Second + udpRetryAfterMove + udpRetryFirst, false, true, true, tcp},
		}, udpRetryAfterMove}, // a new first move: short again
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var tr epTrack
			tr.setEP(tc.steps[0].wantEP)
			for i, s := range tc.steps {
				in := epTick{working: s.working, otherWorks: s.otherWorks, alone: tc.alone, wait: wait}
				if tc.alone {
					in.wait = 3 * wait
				}
				moved := tr.step(t0.Add(s.at), eps, in)
				if moved != s.wantMoved || tr.ep != s.wantEP {
					t.Fatalf("step %d (+%v): moved %v ep %s, want %v %s", i, s.at, moved, tr.ep, s.wantMoved, s.wantEP)
				}
			}
			if tr.retryGap != tc.wantGap {
				t.Errorf("retry gap %v, want %v", tr.retryGap, tc.wantGap)
			}
		})
	}
	var tr epTrack // the gap stops at udpRetryMax
	tr.setEP(tcp)
	tr.retryGap = udpRetryMax
	now := t0
	for _, s := range []bool{true, true} {
		tr.step(now, eps, epTick{working: s, otherWorks: true, wait: wait})
		now = now.Add(udpRetryMax)
	}
	tr.step(now, eps, epTick{otherWorks: true, wait: wait})
	tr.step(now.Add(wait), eps, epTick{otherWorks: true, wait: wait})
	if tr.ep != tcp || tr.retryGap != udpRetryMax {
		t.Errorf("after a failed try at the max gap: ep %s gap %v, want %s %v", tr.ep, tr.retryGap, tcp, udpRetryMax)
	}
}
