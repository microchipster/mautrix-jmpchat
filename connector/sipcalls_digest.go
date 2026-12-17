//go:build sipcalls

// SPDX-FileCopyrightText: 2026 Slavi Pantaleev
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package connector

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/williamkray/mrtc-sip-bridge/pkg/core"
	"github.com/williamkray/mrtc-sip-bridge/pkg/hostkit"
)

const callDigestMaxCallers = 20

type callDigestCaller struct {
	Calls    int
	LastSeen time.Time
	Outcomes map[string]int
}

type callDigestState struct {
	Since    time.Time
	Calls    int
	Callers  map[string]*callDigestCaller
	Withheld int
}

// recordCallDigest adds a non-roster inbound call (or a withheld/invalid
// inbound call when nonRoster is false and RemoteE164 is empty) to the next
// management-room digest.
func (x *callsExt) recordCallDigest(loginID networkid.UserLoginID, res core.CallResult, nonRoster bool) {
	if x == nil {
		return
	}
	inbound := res.Direction == "inbound"
	withheld := inbound && strings.TrimSpace(res.RemoteE164) == ""
	if !nonRoster && !withheld {
		return
	}
	now := res.EndedAt
	if now.IsZero() {
		now = res.StartedAt
	}
	if now.IsZero() {
		now = time.Now()
	}
	x.digestMu.Lock()
	defer x.digestMu.Unlock()
	if x.digests == nil {
		x.digests = map[networkid.UserLoginID]*callDigestState{}
	}
	st := x.digests[loginID]
	if st == nil {
		st = &callDigestState{Since: now, Callers: map[string]*callDigestCaller{}}
		x.digests[loginID] = st
	}
	if withheld {
		st.Withheld++
		return
	}
	number := strings.TrimSpace(res.RemoteE164)
	if number == "" {
		return
	}
	st.Calls++
	caller := st.Callers[number]
	if caller == nil {
		caller = &callDigestCaller{Outcomes: map[string]int{}}
		st.Callers[number] = caller
	}
	caller.Calls++
	if now.After(caller.LastSeen) {
		caller.LastSeen = now
	}
	caller.Outcomes[digestOutcome(res)]++
}

// digestOutcome classifies a call outcome for digest counts.
func digestOutcome(res core.CallResult) string {
	switch res.Outcome {
	case "answered":
		return "answered"
	case "timeout":
		return "missed"
	case "cancelled":
		if res.Direction == "inbound" {
			return "missed"
		}
		return "cancelled"
	case "busy":
		return "busy"
	case "declined":
		return "declined"
	case "rejected":
		return "rejected"
	case "failed":
		return "failed"
	}
	if res.Outcome == "" {
		return "ended"
	}
	return res.Outcome
}

// startCallDigestLoop starts the periodic non-roster call digest.
func (x *callsExt) startCallDigestLoop() {
	interval := x.cfg.CallDigestInterval()
	if interval <= 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	x.mu.Lock()
	x.digestCancel = cancel
	x.mu.Unlock()
	x.digestWG.Add(1)
	go func() {
		defer x.digestWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				x.flushCallDigests()
			}
		}
	}()
}

// stopCallDigestLoop stops the periodic digest loop and waits for it to exit.
func (x *callsExt) stopCallDigestLoop() {
	x.mu.Lock()
	cancel := x.digestCancel
	x.digestCancel = nil
	x.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	x.digestWG.Wait()
}

// flushCallDigests sends one management notice per login with pending
// non-roster/withheld call activity and resets the in-memory window.
func (x *callsExt) flushCallDigests() {
	if x == nil || x.br == nil {
		return
	}
	x.digestMu.Lock()
	pending := x.digests
	x.digests = map[networkid.UserLoginID]*callDigestState{}
	x.digestMu.Unlock()
	for loginID, st := range pending {
		if st == nil || (st.Calls == 0 && st.Withheld == 0) {
			continue
		}
		ul := x.br.GetCachedUserLoginByID(loginID)
		if ul == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		text := x.renderCallDigest(ctx, ul, st, time.Now())
		cancel()
		if text != "" {
			x.notifyManagement(loginID, text)
		}
	}
}

// renderCallDigest formats the digest text for one login.
func (x *callsExt) renderCallDigest(ctx context.Context, ul *bridgev2.UserLogin, st *callDigestState, now time.Time) string {
	if st == nil || (st.Calls == 0 && st.Withheld == 0) {
		return ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	type callerRow struct {
		number string
		caller *callDigestCaller
	}
	rows := make([]callerRow, 0, len(st.Callers))
	for number, caller := range st.Callers {
		rows = append(rows, callerRow{number: number, caller: caller})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].caller.Calls != rows[j].caller.Calls {
			return rows[i].caller.Calls > rows[j].caller.Calls
		}
		return rows[i].caller.LastSeen.After(rows[j].caller.LastSeen)
	})
	windowStart := st.Since
	if windowStart.IsZero() {
		windowStart = now
	}
	var b strings.Builder
	window := formatDigestWindow(windowStart, now)
	if len(rows) > 0 {
		fmt.Fprintf(&b, "Call digest (%s): %d non-roster caller(s), %d call(s)",
			window, len(rows), st.Calls)
		limit := len(rows)
		if limit > callDigestMaxCallers {
			limit = callDigestMaxCallers
		}
		for _, row := range rows[:limit] {
			b.WriteString("\n- ")
			b.WriteString(x.formatDigestCaller(ctx, ul, row.number, row.caller))
		}
		if len(rows) > limit {
			fmt.Fprintf(&b, "\n- … and %d more non-roster caller(s)", len(rows)-limit)
		}
	} else {
		fmt.Fprintf(&b, "Call digest (%s): no non-roster callers", window)
	}
	if st.Withheld > 0 {
		fmt.Fprintf(&b, "\nWithheld/invalid callers rejected: %d", st.Withheld)
	}
	return b.String()
}

// formatDigestCaller renders one caller line with number/region, interval
// outcomes, lifetime count and whatever local hints we have (name/chat history).
func (x *callsExt) formatDigestCaller(ctx context.Context, ul *bridgev2.UserLogin, number string, caller *callDigestCaller) string {
	meta := loginMeta(ul)
	label := number
	if region := callerRegionLabel(number); region != "" {
		label += " (" + region + ")"
	}
	parts := []string{fmt.Sprintf("%d call(s)", caller.Calls)}
	if outcomes := formatDigestOutcomes(caller.Outcomes); outcomes != "" {
		parts[0] += " (" + outcomes + ")"
	}
	if meta != nil {
		if stat, ok := meta.CallerStats[number]; ok && stat.Calls > 0 {
			lifetime := fmt.Sprintf("total %d", stat.Calls)
			if !stat.FirstSeen.IsZero() {
				lifetime += " since " + stat.FirstSeen.UTC().Format("2006-01-02")
			}
			parts = append(parts, lifetime)
		}
	}
	if hint := x.describeDigestCaller(ctx, ul, number); hint != "" {
		parts = append(parts, hint)
	}
	return label + " — " + strings.Join(parts, "; ")
}

// describeDigestCaller returns local identity/chat hints for a number.
func (x *callsExt) describeDigestCaller(ctx context.Context, ul *bridgev2.UserLogin, number string) string {
	if x == nil || x.br == nil || number == "" {
		return ""
	}
	hints := make([]string, 0, 2)
	jid := number + "@cheogram.com"
	display := hostkit.DisplayContactName(contactDisplayName(ctx, x.br, jid))
	if display != "" && display != number && display != jid {
		hints = append(hints, fmt.Sprintf("name %q", display))
	}
	key := networkid.PortalKey{ID: MakePortalID(jid)}
	if x.br.Config != nil && x.br.Config.SplitPortals && ul != nil {
		key.Receiver = ul.ID
	}
	portal, err := x.br.GetExistingPortalByKey(ctx, key)
	if err == nil && portal != nil && portal.MXID != "" {
		stats := getPortalInteractionStats(ctx, x.br, portal)
		if stats.MessageCount > 0 {
			hints = append(hints, fmt.Sprintf("existing chat (%d msgs)", stats.MessageCount))
		} else {
			hints = append(hints, "existing chat")
		}
	} else {
		hints = append(hints, "new number, no chat")
	}
	return strings.Join(hints, "; ")
}

// formatDigestWindow renders "Dec 17 19:00–20:00 UTC" (with the date repeated
// when the window crosses midnight).
func formatDigestWindow(start, end time.Time) string {
	start = start.UTC()
	end = end.UTC()
	startLabel := start.Format("Jan 2 15:04")
	endLabel := end.Format("15:04")
	if start.Format("2006-01-02") != end.Format("2006-01-02") {
		endLabel = end.Format("Jan 2 15:04")
	}
	return startLabel + "–" + endLabel + " UTC"
}

// formatDigestOutcomes renders outcome counts in a stable order.
func formatDigestOutcomes(outcomes map[string]int) string {
	if len(outcomes) == 0 {
		return ""
	}
	order := []string{"answered", "missed", "cancelled", "declined", "busy", "rejected", "failed", "ended"}
	seen := make(map[string]bool, len(outcomes))
	parts := make([]string, 0, len(outcomes))
	for _, key := range order {
		if n := outcomes[key]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, key))
			seen[key] = true
		}
	}
	var rest []string
	for key, n := range outcomes {
		if !seen[key] && n > 0 {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	for _, key := range rest {
		parts = append(parts, fmt.Sprintf("%d %s", outcomes[key], key))
	}
	return strings.Join(parts, ", ")
}

var callingCodeCountries = map[string]string{
	"1":   "US/CA",
	"7":   "RU/KZ",
	"20":  "EG",
	"27":  "ZA",
	"31":  "NL",
	"32":  "BE",
	"33":  "FR",
	"34":  "ES",
	"39":  "IT",
	"40":  "RO",
	"41":  "CH",
	"43":  "AT",
	"44":  "UK",
	"45":  "DK",
	"46":  "SE",
	"47":  "NO",
	"48":  "PL",
	"49":  "DE",
	"52":  "MX",
	"55":  "BR",
	"61":  "AU",
	"62":  "ID",
	"63":  "PH",
	"64":  "NZ",
	"65":  "SG",
	"66":  "TH",
	"81":  "JP",
	"82":  "KR",
	"86":  "CN",
	"91":  "IN",
	"92":  "PK",
	"95":  "MM",
	"98":  "IR",
	"234": "NG",
	"254": "KE",
	"351": "PT",
	"353": "IE",
	"358": "FI",
	"380": "UA",
	"420": "CZ",
	"421": "SK",
	"972": "IL",
	"966": "SA",
	"971": "AE",
}

// callerRegionLabel gives a rough country/region hint from the E.164 prefix.
func callerRegionLabel(number string) string {
	if !strings.HasPrefix(number, "+") {
		return ""
	}
	digits := strings.TrimPrefix(number, "+")
	for _, n := range []int{3, 2, 1} {
		if len(digits) >= n {
			if label, ok := callingCodeCountries[digits[:n]]; ok {
				return label
			}
		}
	}
	return ""
}
