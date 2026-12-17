//go:build sipcalls

// SPDX-FileCopyrightText: 2026 Slavi Pantaleev
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package connector

import (
	"context"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/williamkray/mrtc-sip-bridge/pkg/core"
)

func TestSipCallHistoryEntry(t *testing.T) {
	t.Parallel()
	now := time.Now()
	entry, ok := sipCallHistoryEntry(core.CallResult{
		Direction:       "inbound",
		RemoteE164:      "+15551234567",
		Outcome:         "timeout",
		StartedAt:       now,
		DurationSeconds: 12,
	}, "+15551234567")
	if !ok {
		t.Fatal("valid E.164 result was rejected")
	}
	if entry.Number != "+15551234567" || entry.Direction != "incoming" || entry.Status != "missed" || entry.DurationSeconds != 12 || !entry.StartedAt.Equal(now) {
		t.Fatalf("unexpected history entry: %+v", entry)
	}
	if _, ok := sipCallHistoryEntry(core.CallResult{Direction: "inbound", RemoteE164: ""}, ""); ok {
		t.Fatal("withheld call must not become a history entry")
	}
	if _, ok := sipCallHistoryEntry(core.CallResult{Direction: "inbound", RemoteE164: "99999999011172105103170"}, "99999999011172105103170"); ok {
		t.Fatal("malformed caller id must not become a history entry")
	}
	out, ok := sipCallHistoryEntry(core.CallResult{Direction: "outbound", RemoteE164: "+15557654321", Outcome: "answered", DurationSeconds: 9}, "+15557654321")
	if !ok || out.Direction != "outgoing" || out.Status != "completed" {
		t.Fatalf("unexpected outbound entry: %+v ok=%v", out, ok)
	}
}

func TestSipCallHistoryStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		dir, outcome, want string
	}{
		{"inbound", "answered", "completed"},
		{"inbound", "timeout", "missed"},
		{"inbound", "cancelled", "missed"},
		{"outbound", "timeout", "no answer"},
		{"outbound", "cancelled", "cancelled"},
		{"inbound", "busy", "busy"},
		{"inbound", "declined", "declined"},
		{"inbound", "rejected", "rejected"},
		{"inbound", "failed", "failed"},
	}
	for _, tc := range cases {
		if got := sipCallHistoryStatus(tc.dir, tc.outcome); got != tc.want {
			t.Errorf("sipCallHistoryStatus(%q, %q) = %q, want %q", tc.dir, tc.outcome, got, tc.want)
		}
	}
}

func TestCallerRegionLabel(t *testing.T) {
	t.Parallel()
	for number, want := range map[string]string{
		"+15551234567":  "US/CA",
		"+447700900123": "UK",
		"+819012345678": "JP",
		"+9991234567":   "",
		"15551234567":   "",
	} {
		if got := callerRegionLabel(number); got != want {
			t.Errorf("callerRegionLabel(%q) = %q, want %q", number, got, want)
		}
	}
}

func TestTouchCallerStatBounds(t *testing.T) {
	t.Parallel()
	meta := &LoginMetadata{}
	base := time.Now().Add(-time.Hour)
	for i := 0; i < callerStatsLimit+5; i++ {
		number := "+1555" + strings.Repeat("0", 3) + string(rune('0'+i%10)) + time.Duration(i).String()
		ts := base.Add(time.Duration(i) * time.Second)
		touchCallerStat(meta, number, ts, ts)
	}
	if len(meta.CallerStats) > callerStatsLimit {
		t.Fatalf("CallerStats length = %d, want <= %d", len(meta.CallerStats), callerStatsLimit)
	}
	fresh := base.Add(time.Duration(callerStatsLimit+10) * time.Second)
	touchCallerStat(meta, "+15550000000", fresh, fresh)
	st := meta.CallerStats["+15550000000"]
	if st.Calls != 1 || st.FirstSeen.IsZero() || st.LastSeen.IsZero() {
		t.Fatalf("unexpected caller stat: %+v", st)
	}
}

func TestRenderCallDigest(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)
	ul := &bridgev2.UserLogin{UserLogin: &database.UserLogin{
		ID: networkid.UserLoginID("login-1"),
		Metadata: &LoginMetadata{
			CallerStats: map[string]CallerStat{
				"+16287262892": {FirstSeen: now.Add(-24 * time.Hour), LastSeen: now, Calls: 4},
			},
		},
	}}
	st := &callDigestState{
		Since: now.Add(-time.Hour),
		Calls: 3,
		Callers: map[string]*callDigestCaller{
			"+16287262892": {
				Calls:    2,
				LastSeen: now,
				Outcomes: map[string]int{"missed": 1, "answered": 1},
			},
			"+12129845612": {
				Calls:    1,
				LastSeen: now.Add(-10 * time.Minute),
				Outcomes: map[string]int{"missed": 1},
			},
		},
		Withheld: 2,
	}
	x := &callsExt{}
	text := x.renderCallDigest(context.Background(), ul, st, now)
	for _, want := range []string{
		"2 non-roster caller(s), 3 call(s)",
		"+16287262892 (US/CA)",
		"2 call(s) (1 answered, 1 missed)",
		"total 4 since 2026-12-16",
		"+12129845612 (US/CA)",
		"Withheld/invalid callers rejected: 2",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("digest missing %q:\n%s", want, text)
		}
	}
	if head := strings.SplitN(text, "\n", 2)[0]; !strings.Contains(head, "Dec 17 19:00–20:00 UTC") {
		t.Errorf("digest header window wrong: %q", head)
	}
	empty := x.renderCallDigest(context.Background(), &bridgev2.UserLogin{}, &callDigestState{Since: now, Withheld: 1}, now)
	if !strings.Contains(empty, "no non-roster callers") || !strings.Contains(empty, "Withheld/invalid callers rejected: 1") {
		t.Errorf("unexpected withheld-only digest: %q", empty)
	}
}
