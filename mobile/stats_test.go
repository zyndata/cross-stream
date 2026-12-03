package xscore

import (
	"encoding/json"
	"testing"

	"github.com/zyndata/cross-stream/internal/relay"
)

// TestStatsJSONRelayCounters: the app's Stats document carries the running
// relay's counters, including the packets the phone failed to send (kept
// out of dropped). Before, the send errors reached only the hub (stats
// message, xs-hubctl paths), so the phone's own view and its shared
// diagnostics still read "dropped 0" while the kernel refused packets.
func TestStatsJSONRelayCounters(t *testing.T) {
	tests := []struct {
		name string
		st   relay.Stats
		want map[string]float64
	}{
		{"no send errors", relay.Stats{Connected: true, BytesUp: 10, Dropped: 1},
			map[string]float64{"bytes_up": 10, "dropped": 1, "send_errors_up": 0, "send_errors_down": 0}},
		{"send errors both ways", relay.Stats{Connected: true, RelayID: "r1", PathID: 3, BytesUp: 1000, BytesDown: 2000,
			PeriodUsed: 3000, Dropped: 4, ProxyFlows: 5, SendErrUp: 25, SendErrDown: 2},
			map[string]float64{"path_id": 3, "bytes_up": 1000, "bytes_down": 2000, "period_used": 3000, "dropped": 4,
				"proxy_flows": 5, "send_errors_up": 25, "send_errors_down": 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := statsJSON{Running: true}
			s.setRelay(tc.st)
			b, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if got["connected"] != true || got["relay_id"] != nilIfEmpty(tc.st.RelayID) {
				t.Fatalf("connected/relay_id in %s", b)
			}
			for k, v := range tc.want {
				if n, ok := got[k].(float64); !ok || n != v {
					t.Fatalf("%s = %v, want %v in %s", k, got[k], v, b)
				}
			}
		})
	}
}

// nilIfEmpty is what an omitempty string field decodes to.
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
