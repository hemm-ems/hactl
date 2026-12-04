package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/companion"
)

func TestWriteWireguardStatus_ActiveWithMonitor(t *testing.T) {
	reresolveAgo := 305
	st := &companion.WireGuardStatusResponse{
		Tunnel:    "wg0",
		State:     "active",
		Interface: &companion.WireGuardIface{PublicKey: "PUB", ListeningPort: 57775},
		Peers: []companion.WireGuardPeer{{
			Endpoint:        "87.123.51.187:51826",
			LatestHandshake: "1m46s",
			TransferRx:      "1.23 KiB",
			TransferTx:      "4.56 KiB",
		}},
		Monitor: &companion.WireGuardMonitor{
			Running:              true,
			Hostnames:            []string{"pi.example.org"},
			Healthy:              true,
			Resolved:             map[string]string{"pi.example.org": "87.123.51.187"},
			LastReresolveSecsAgo: &reresolveAgo,
		},
	}
	var buf bytes.Buffer
	writeWireguardStatus(&buf, st)
	out := buf.String()

	for _, want := range []string{
		"wireguard wg0  active",
		"rx=1.23 KiB tx=4.56 KiB",
		"hs=1m46s",
		"monitor  running  hostnames=1",
		"last re-resolve  5m5s ago → 87.123.51.187",
		"state  healthy",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\n--- got ---\n%s", want, out)
		}
	}
}

func TestWriteWireguardStatus_MonitorBackoff(t *testing.T) {
	nextRetry := 30
	st := &companion.WireGuardStatusResponse{
		Tunnel: "wg0",
		State:  "active",
		Peers:  []companion.WireGuardPeer{{Endpoint: "1.2.3.4:51820", LatestHandshake: "never"}},
		Monitor: &companion.WireGuardMonitor{
			Running:       true,
			Hostnames:     []string{"pi.example.org"},
			Healthy:       false,
			Attempt:       3,
			NextRetrySecs: &nextRetry,
			LastError:     "re-resolve failed for pi.example.org",
		},
	}
	var buf bytes.Buffer
	writeWireguardStatus(&buf, st)
	out := buf.String()

	for _, want := range []string{
		"state  reconnecting (attempt 3, next in 30s)",
		"last error  re-resolve failed for pi.example.org",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\n--- got ---\n%s", want, out)
		}
	}
}

// TestWriteWireguardStatus_ResolvedRenderIsDeterministic — a monitor tracking
// several hostnames renders their resolved addresses in hostname order,
// byte-identically on every run.
//
// m.Resolved is a map, and this view once printed one arbitrary entry of it,
// labelled "the most recent resolved address" — sixty runs against a
// byte-identical companion response produced three different outputs (H-16,
// the defect that put the map-range surface in dev/surfaces/). Forty renders
// make an unsorted walk vanishingly unlikely to pass by luck.
func TestWriteWireguardStatus_ResolvedRenderIsDeterministic(t *testing.T) {
	reresolveAgo := 61
	st := &companion.WireGuardStatusResponse{
		Tunnel: "wg0",
		State:  "active",
		Monitor: &companion.WireGuardMonitor{
			Running:   true,
			Hostnames: []string{"a.example.org", "b.example.org", "c.example.org"},
			Healthy:   true,
			Resolved: map[string]string{
				"c.example.org": "10.0.0.3",
				"a.example.org": "10.0.0.1",
				"b.example.org": "10.0.0.2",
			},
			LastReresolveSecsAgo: &reresolveAgo,
		},
	}

	want := "last re-resolve  1m1s ago → 10.0.0.1 10.0.0.2 10.0.0.3"
	for run := range 40 {
		var buf bytes.Buffer
		writeWireguardStatus(&buf, st)
		if out := buf.String(); !strings.Contains(out, want) {
			t.Fatalf("run %d: resolved addresses are not rendered in hostname order:\nwant %q\n--- got ---\n%s",
				run, want, out)
		}
	}
}

func TestWriteWireguardStatus_NoMonitor(t *testing.T) {
	st := &companion.WireGuardStatusResponse{Tunnel: "wg0", State: "active"}
	var buf bytes.Buffer
	writeWireguardStatus(&buf, st)
	if !strings.Contains(buf.String(), "monitor  not running") {
		t.Errorf("expected 'monitor not running', got:\n%s", buf.String())
	}
}

func TestWriteCompanionLogs(t *testing.T) {
	res := &companion.LogsResponse{Entries: []companion.LogEntry{
		{Ts: 1780696789, Level: "WARNING", Name: "companion.wg_monitor", Message: "stale handshake on wg0"},
	}}

	// Component filtered: name omitted.
	var filtered bytes.Buffer
	writeCompanionLogs(&filtered, res, true)
	if strings.Contains(filtered.String(), "wg_monitor") {
		t.Errorf("filtered output should omit logger name, got: %s", filtered.String())
	}
	if !strings.Contains(filtered.String(), "WARNING") || !strings.Contains(filtered.String(), "stale handshake on wg0") {
		t.Errorf("filtered output missing level/message, got: %s", filtered.String())
	}

	// Unfiltered: trimmed logger name shown.
	var unfiltered bytes.Buffer
	writeCompanionLogs(&unfiltered, res, false)
	if !strings.Contains(unfiltered.String(), "wg_monitor: stale handshake on wg0") {
		t.Errorf("unfiltered output missing trimmed name, got: %s", unfiltered.String())
	}
}

// TestWriteCompanionLogs_Traceback — a record logged with an exception carries
// its traceback after a newline (companion v2026.11.6, hactl-companion #166).
// Its further lines print indented, so every record still starts with its time.
func TestWriteCompanionLogs_Traceback(t *testing.T) {
	res := &companion.LogsResponse{Entries: []companion.LogEntry{
		{Ts: 1780696789, Level: "WARNING", Name: "companion.routes.config",
			Message: "GET /v1/config/file esphome/bad.yaml: YAML error\nTraceback (most recent call last):\n  File \"x.py\", line 1\nScannerError: boom\n"},
		{Ts: 1780696790, Level: "INFO", Name: "companion.app", Message: "next"},
	}}
	var buf bytes.Buffer
	writeCompanionLogs(&buf, res, false)
	ts1 := time.Unix(1780696789, 0).Format("15:04:05")
	ts2 := time.Unix(1780696790, 0).Format("15:04:05")
	want := ts1 + " WARNING routes.config: GET /v1/config/file esphome/bad.yaml: YAML error\n" +
		"    Traceback (most recent call last):\n" +
		"      File \"x.py\", line 1\n" +
		"    ScannerError: boom\n" +
		ts2 + " INFO  app: next\n"
	if buf.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

// TestWriteCompanionLogs_Empty — the renderer writes rows and nothing else.
//
// It used to print "(no log entries)" itself, which is why `companion logs
// --component <nothing logs under it>` reported the same six words whether the
// add-on had no records at all or the caller's filter had removed them all
// (live-fire #28's class, one command over). The empty answer is composed by
// the caller now, from the narrowings it applied — see runCompanionLogs and
// TestEveryNarrowedListingSaysWhatNarrowedIt.
func TestWriteCompanionLogs_Empty(t *testing.T) {
	var buf bytes.Buffer
	writeCompanionLogs(&buf, &companion.LogsResponse{}, false)
	if buf.String() != "" {
		t.Errorf("the row renderer wrote something for zero rows: %q", buf.String())
	}
}

// TestWriteWireguardStatus_HAForward pins the line the vendored spec's
// `ha_forward` field reaches: decoding a documented field and printing nothing
// would be the D45 shape one step later (decoded, consumed by no answer).
func TestWriteWireguardStatus_HAForward(t *testing.T) {
	refused := "connection refused"
	for _, tc := range []struct {
		name  string
		fwd   *companion.WireGuardForward
		wants []string
		never string
	}{
		{name: "absent_prints_nothing", never: "ha forward"},
		{name: "not_running", fwd: &companion.WireGuardForward{}, wants: []string{"ha forward  not running"}},
		{
			name: "running",
			fwd: &companion.WireGuardForward{
				Running: true, Listening: []string{"10.0.0.1:8123"}, Target: "homeassistant:8123",
				ConnectionsActive: 1, ConnectionsTotal: 7, LastError: &refused,
			},
			wants: []string{"ha forward  10.0.0.1:8123 → homeassistant:8123  (active 1, total 7)", "last error  connection refused"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			writeWireguardStatus(&buf, &companion.WireGuardStatusResponse{Tunnel: "wg0", State: "active", HAForward: tc.fwd})
			out := buf.String()
			for _, want := range tc.wants {
				if !strings.Contains(out, want) {
					t.Errorf("output missing %q\n%s", want, out)
				}
			}
			if tc.never != "" && strings.Contains(out, tc.never) {
				t.Errorf("output must not mention %q\n%s", tc.never, out)
			}
		})
	}
}

// TestWriteWireguardStatus_StartupRetry — an inactive tunnel the add-on is still
// trying to start must not read like one that is simply off (hactl-companion #160).
func TestWriteWireguardStatus_StartupRetry(t *testing.T) {
	next := 84
	for _, tc := range []struct {
		name  string
		retry *companion.WireGuardStartupRetry
		want  string
	}{
		{name: "older_companion", want: "wireguard wg0  inactive\n"},
		{name: "not_retrying", retry: &companion.WireGuardStartupRetry{}, want: "wireguard wg0  inactive\n"},
		{
			name: "waiting",
			retry: &companion.WireGuardStartupRetry{
				Running: true, Attempt: 3, NextRetrySecs: &next, LastError: "DNS resolution failed for endpoint(s): vpn.example.com",
			},
			want: "wireguard wg0  inactive\n" +
				"  startup  retrying (attempt 3, next in 1m24s)\n" +
				"    last error  DNS resolution failed for endpoint(s): vpn.example.com\n",
		},
		{
			name:  "attempt_in_progress",
			retry: &companion.WireGuardStartupRetry{Running: true, Attempt: 4},
			want:  "wireguard wg0  inactive\n  startup  retrying (attempt 4, running now)\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			writeWireguardStatus(&buf, &companion.WireGuardStatusResponse{Tunnel: "wg0", State: "inactive", StartupRetry: tc.retry})
			if buf.String() != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", buf.String(), tc.want)
			}
		})
	}
}
