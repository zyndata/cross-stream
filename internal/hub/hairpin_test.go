package hub

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/hub/uplink"
)

// fakePublicIP answers the STUN check from a settable address.
type fakePublicIP struct {
	mu    sync.Mutex
	addr  netip.Addr
	calls int
}

func (f *fakePublicIP) set(a string) { f.mu.Lock(); f.addr = netip.MustParseAddr(a); f.mu.Unlock() }
func (f *fakePublicIP) n() int       { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }
func (f *fakePublicIP) get(context.Context, string) (netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.addr, nil
}

// settleNet waits until no server network check of link id runs.
func settleNet(t *testing.T, d *Daemon, id string) {
	t.Helper()
	for range 200 {
		d.upMu.Lock()
		ni := d.up.serverNet[id]
		busy := ni != nil && ni.checking
		d.upMu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("check did not finish")
}

func TestServerNetwork(t *testing.T) {
	present := []uplink.Iface{{Name: "usb0", MAC: "02:00:00:00:00:01", Kind: uplink.KindUSB,
		Addr: netip.MustParsePrefix("192.168.42.7/24"), Gateway: netip.MustParseAddr("192.168.42.129")}}
	fp := &fakeProbe{next: uplink.Probe{State: uplink.NetOpen}}
	var routes []string
	d := newCaptiveDaemon(t, &present, fp, &routes)
	pub := &fakePublicIP{}
	pub.set("83.4.56.209") // the phone shares the server's home Wi-Fi
	d.cfg.PublicIP = pub.get
	d.uplinkScan(d.ctx)
	on := true
	if _, err := d.UplinksUpdate(uplink.Params{Uplink: "u1", Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	settle(t, d, "u1")
	d.mu.Lock()
	lp := d.locals["u1"]
	lp.ep = "udp://83.4.56.209:51900"
	d.mu.Unlock()
	tick := func(at time.Time, alive bool) {
		t.Helper()
		d.upMu.Lock()
		lps := []*localPath{lp}
		a := map[uint8]bool{lp.pid: alive}
		d.captiveTickLocked(lps, a, at)
		d.serverNetTickLocked(lps, a, at)
		d.upMu.Unlock()
		settle(t, d, "u1")
		settleNet(t, d, "u1")
	}
	same := func() bool { return d.UplinksList()[0].SameNetServer }

	// Not alive: checked after 15 s, not before.
	t0 := time.Now()
	tick(t0, false)
	tick(t0.Add(10*time.Second), false)
	if pub.n() != 0 || same() {
		t.Fatalf("checked before 15 s (%d)", pub.n())
	}
	tick(t0.Add(16*time.Second), false)
	if pub.n() != 1 || !same() {
		t.Fatalf("after 16 s: %d checks, same %v", pub.n(), same())
	}
	if w := serverNetWarnings(d.UplinksList()); len(w) != 1 {
		t.Fatalf("warnings %q", w)
	}
	// Rechecked every 30 s while it matches; the phone left the Wi-Fi.
	tick(t0.Add(30*time.Second), false)
	if pub.n() != 1 {
		t.Fatalf("rechecked after 14 s (%d)", pub.n())
	}
	pub.set("46.134.178.232")
	tick(t0.Add(47*time.Second), false)
	if pub.n() != 2 || same() {
		t.Fatalf("recheck: %d checks, same %v", pub.n(), same())
	}
	// A clean result is not rechecked during the same dead episode.
	tick(t0.Add(90*time.Second), false)
	if pub.n() != 2 {
		t.Fatalf("clean result rechecked (%d)", pub.n())
	}

	// Alive clears it; the next dead episode checks again.
	tick(t0.Add(100*time.Second), true)
	pub.set("83.4.56.209")
	tick(t0.Add(101*time.Second), false)
	tick(t0.Add(117*time.Second), false)
	if pub.n() != 3 || !same() {
		t.Fatalf("new episode: %d checks, same %v", pub.n(), same())
	}
	tick(t0.Add(118*time.Second), true)
	if same() {
		t.Fatal("still flagged after the path came alive")
	}

	// Off with the captive probe.
	d.cfg.CaptiveURL, d.cfg.ProbeCaptive = "off", nil
	tick(t0.Add(200*time.Second), false)
	tick(t0.Add(300*time.Second), false)
	if pub.n() != 3 {
		t.Fatalf("checked with probes off (%d)", pub.n())
	}
}
