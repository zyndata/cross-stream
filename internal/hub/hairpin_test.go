package hub

import (
	"cmp"
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
	"github.com/zyndata/cross-stream/internal/hub/uplink"
)

// fakePublicIP answers the STUN check from a settable address.
type fakePublicIP struct {
	mu    sync.Mutex
	addr  netip.Addr
	err   error
	calls int
}

// set makes the check answer a ("fail": the check fails).
func (f *fakePublicIP) set(a string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a == "fail" {
		f.err = errors.New("no STUN answer")
		return
	}
	f.addr, f.err = netip.MustParseAddr(a), nil
}

func (f *fakePublicIP) n() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }
func (f *fakePublicIP) get(context.Context, string) (netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.addr, f.err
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

const (
	serverIP = "83.4.56.209"    // the server's home router: the phone shares its Wi-Fi
	mobileIP = "46.134.178.232" // the phone's mobile data
)

// newServerNetDaemon runs local link u1 of kind towards a server at
// serverIP; its public IP checks are answered by pub.
func newServerNetDaemon(t *testing.T, pub *fakePublicIP, kind uplink.Kind, driver string) (*Daemon, *localPath) {
	t.Helper()
	present := []uplink.Iface{{Name: "if0", MAC: "02:00:00:00:00:01", Kind: kind, Driver: driver,
		Addr: netip.MustParsePrefix("192.168.42.7/24"), Gateway: netip.MustParseAddr("192.168.42.129")}}
	fp := &fakeProbe{next: uplink.Probe{State: uplink.NetOpen}}
	var routes []string
	d := newCaptiveDaemon(t, &present, fp, &routes)
	d.cfg.PublicIP = pub.get
	d.uplinkScan(d.ctx)
	on := true
	if _, err := d.UplinksUpdate(uplink.Params{Uplink: "u1", Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	settle(t, d, "u1")
	d.mu.Lock()
	lp := d.locals["u1"]
	lp.ep = "udp://" + serverIP + ":51900"
	d.mu.Unlock()
	return d, lp
}

// netStep is one uplinkTick of TestServerNetwork.
type netStep struct {
	at    time.Duration // since the first tick
	alive bool          // the path's bond state
	pub   string        // the link's public IP from this step on ("fail": no answer; "": unchanged)
	calls int           // public IP checks so far
	same  bool          // UplinkStatus.SameNetServer after the tick
}

func TestServerNetwork(t *testing.T) {
	s := time.Second
	const never = time.Hour
	cases := []struct {
		name     string
		kind     uplink.Kind   // "": USB
		driver   string        // "": rndis_host (an Android USB tether)
		clientAt time.Duration // the hub's tunnel client is there from this tick on
		off      bool          // -captive-url off
		steps    []netStep
	}{
		{name: "new path on the server's network: warned after 3 s, rechecked every 30 s, cleared when alive",
			steps: []netStep{
				{at: 0, pub: serverIP},
				{at: 2 * s},
				{at: 3 * s, calls: 1, same: true},
				{at: 32 * s, calls: 1, same: true},
				{at: 33 * s, calls: 2, same: true},
				{at: 34 * s, alive: true, calls: 2},
			}},
		{name: "phone on USB turns its Wi-Fi on: warned 3 s after its path dies",
			steps: []netStep{
				{at: 0, alive: true, pub: mobileIP},
				{at: 10 * s, alive: true, pub: serverIP},
				{at: 11 * s},
				{at: 13 * s},
				{at: 14 * s, calls: 1, same: true},
				{at: 20 * s, alive: true, calls: 1},
			}},
		{name: "phone on Bluetooth that was alive waits 15 s (an idle backup path sleeps)", kind: uplink.KindBluetooth,
			steps: []netStep{
				{at: 0, alive: true, pub: serverIP},
				{at: 1 * s},
				{at: 4 * s},
				{at: 15 * s},
				{at: 16 * s, calls: 1, same: true},
			}},
		{name: "iPhone on USB turns its Wi-Fi on: warned 3 s after its path dies", driver: "ipheth",
			steps: []netStep{
				{at: 0, alive: true, pub: serverIP},
				{at: 1 * s},
				{at: 3 * s},
				{at: 4 * s, calls: 1, same: true},
			}},
		{name: "USB Ethernet adapter that was alive waits 15 s", driver: "r8152",
			steps: []netStep{
				{at: 0, alive: true, pub: serverIP},
				{at: 1 * s},
				{at: 4 * s},
				{at: 15 * s},
				{at: 16 * s, calls: 1, same: true},
			}},
		{name: "phone path on mobile data drops: checked, never warned",
			steps: []netStep{
				{at: 0, alive: true, pub: mobileIP},
				{at: 1 * s},
				{at: 4 * s, calls: 1},
				{at: 15 * s, calls: 1},
				{at: 16 * s, calls: 2}, // still dead at 15 s: once more
				{at: 60 * s, calls: 2},
				{at: 61 * s, alive: true, calls: 2},
			}},
		{name: "Ethernet path that was alive waits 15 s", kind: uplink.KindEthernet,
			steps: []netStep{
				{at: 0, alive: true, pub: serverIP},
				{at: 1 * s},
				{at: 4 * s},
				{at: 15 * s},
				{at: 16 * s, calls: 1, same: true},
				{at: 17 * s, alive: true, calls: 1},
			}},
		{name: "new Ethernet path on the server's network: warned after 3 s", kind: uplink.KindEthernet,
			steps: []netStep{
				{at: 0, pub: serverIP},
				{at: 2 * s},
				{at: 3 * s, calls: 1, same: true},
			}},
		{name: "phone leaves the Wi-Fi: the recheck clears it",
			steps: []netStep{
				{at: 0, pub: serverIP},
				{at: 3 * s, calls: 1, same: true},
				{at: 20 * s, pub: mobileIP, calls: 1, same: true},
				{at: 33 * s, calls: 2},
				{at: 90 * s, calls: 2}, // a clean result past 15 s holds for this dead episode
			}},
		{name: "slow first handshake on another network: never warned",
			steps: []netStep{
				{at: 0, pub: mobileIP},
				{at: 2 * s},
				{at: 3 * s, calls: 1},
				{at: 4 * s, calls: 1},
				{at: 14 * s, calls: 1},
				{at: 15 * s, calls: 2},
				{at: 20 * s, calls: 2},
				{at: 21 * s, alive: true, calls: 2},
			}},
		{name: "phone joins the server's Wi-Fi after a clean early check: caught at 15 s",
			steps: []netStep{
				{at: 0, pub: mobileIP},
				{at: 3 * s, calls: 1},
				{at: 8 * s, pub: serverIP, calls: 1},
				{at: 14 * s, calls: 1},
				{at: 15 * s, calls: 2, same: true},
				{at: 44 * s, calls: 2, same: true},
				{at: 45 * s, calls: 3, same: true},
			}},
		{name: "first handshake within 3 s: not checked",
			steps: []netStep{
				{at: 0, pub: serverIP},
				{at: 2 * s, alive: true},
				{at: 10 * s, alive: true},
			}},
		{name: "hub start: 3 s from the tunnel client, not from the path", clientAt: 5 * s,
			steps: []netStep{
				{at: 0, pub: serverIP},
				{at: 3 * s},
				{at: 5 * s},
				{at: 7 * s},
				{at: 8 * s, calls: 1, same: true},
			}},
		{name: "no tunnel client: checked at 15 s", clientAt: never,
			steps: []netStep{
				{at: 0, pub: serverIP},
				{at: 3 * s},
				{at: 14 * s},
				{at: 15 * s, calls: 1, same: true},
			}},
		{name: "early check fails: once more at 15 s",
			steps: []netStep{
				{at: 0, pub: "fail"},
				{at: 3 * s, calls: 1},
				{at: 10 * s, pub: serverIP, calls: 1},
				{at: 14 * s, calls: 1},
				{at: 15 * s, calls: 2, same: true},
			}},
		{name: "check at 15 s fails: not tried again",
			steps: []netStep{
				{at: 0, pub: "fail"},
				{at: 3 * s, calls: 1},
				{at: 15 * s, calls: 2},
				{at: 60 * s, calls: 2},
			}},
		{name: "captive probe off: never checked", off: true,
			steps: []netStep{
				{at: 0, pub: serverIP},
				{at: 3 * s},
				{at: 20 * s},
				{at: 60 * s},
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub := &fakePublicIP{}
			d, lp := newServerNetDaemon(t, pub, cmp.Or(tc.kind, uplink.KindUSB), cmp.Or(tc.driver, "rndis_host"))
			if tc.off {
				d.cfg.CaptiveURL, d.cfg.ProbeCaptive = "off", nil
			}
			t0 := time.Now()
			for i, st := range tc.steps {
				if st.pub != "" {
					pub.set(st.pub)
				}
				if st.at >= tc.clientAt && d.client.Load() == nil {
					d.client.Store(&Client{})
				}
				d.upMu.Lock()
				lps := []*localPath{lp}
				a := map[uint8]bool{lp.pid: st.alive}
				d.captiveTickLocked(lps, a, t0.Add(st.at))
				d.serverNetTickLocked(lps, a, t0.Add(st.at))
				d.upMu.Unlock()
				settle(t, d, "u1")
				settleNet(t, d, "u1")
				same := d.UplinksList()[0].SameNetServer
				if pub.n() != st.calls || same != st.same {
					t.Fatalf("step %d (%v): %d checks, same %v; want %d, %v", i, st.at, pub.n(), same, st.calls, st.same)
				}
				want := 0
				if st.same {
					want = 1
				}
				if w := serverNetWarnings(d.UplinksList()); len(w) != want {
					t.Fatalf("step %d (%v): warnings %q", i, st.at, w)
				}
			}
		})
	}
}

// A check that ends just after the path came ALIVE is not shown: the bond
// report wins until the next tick drops the check.
func TestServerNetworkHiddenWhenAlive(t *testing.T) {
	cases := []struct {
		name  string
		state string // the path's bond state in the report ("": not in it)
		want  bool
	}{
		{"no bond path", "", true},
		{"dead", bond.Dead.String(), true},
		{"suspect", bond.Suspect.String(), true},
		{"alive", bond.Alive.String(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub := &fakePublicIP{}
			pub.set(serverIP)
			d, lp := newServerNetDaemon(t, pub, uplink.KindUSB, "rndis_host")
			t0 := time.Now()
			for _, at := range []time.Time{t0, t0.Add(CaptiveFailAfter)} { // checked by now in any case
				d.upMu.Lock()
				lps := []*localPath{lp}
				d.captiveTickLocked(lps, nil, at)
				d.serverNetTickLocked(lps, nil, at)
				d.upMu.Unlock()
				settleNet(t, d, "u1")
			}
			var rep PathReport
			if tc.state != "" {
				rep.Bond.Paths = []bond.PathStats{{ID: lp.pid, State: tc.state}}
			}
			if got := d.uplinkStatus(rep, nil)[0].SameNetServer; got != tc.want {
				t.Fatalf("SameNetServer %v, want %v", got, tc.want)
			}
		})
	}
}
