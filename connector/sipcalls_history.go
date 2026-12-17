//go:build sipcalls

// SPDX-FileCopyrightText: 2026 Slavi Pantaleev
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package connector

import (
	"context"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"

	"github.com/williamkray/mrtc-sip-bridge/pkg/calls"
	"github.com/williamkray/mrtc-sip-bridge/pkg/core"
	"github.com/williamkray/mrtc-sip-bridge/pkg/hostkit"
	"github.com/williamkray/mrtc-sip-bridge/pkg/phone"
)

// callAPIProxy wraps the call manager so outgoing calls can be handed to the
// manager from the hostkit command/widget API. Call history is recorded when
// the call actor finishes (OnCallFinished), not when it is placed.
type callAPIProxy struct {
	x   *callsExt
	mgr hostkit.CallAPI
}

var _ hostkit.CallAPI = (*callAPIProxy)(nil)

func (p *callAPIProxy) PlaceCall(ctx context.Context, login core.LoginRef, req calls.PlaceCallRequest) (string, string, error) {
	return p.mgr.PlaceCall(ctx, login, req)
}

func (p *callAPIProxy) CheckDestination(login core.LoginRef, e164 string) error {
	return p.mgr.CheckDestination(login, e164)
}

func (p *callAPIProxy) Hangup(ctx context.Context, login core.LoginRef, roomID id.RoomID) error {
	return p.mgr.Hangup(ctx, login, roomID)
}

func (p *callAPIProxy) SendDTMF(ctx context.Context, login core.LoginRef, roomID id.RoomID, digits string) (int, error) {
	return p.mgr.SendDTMF(ctx, login, roomID, digits)
}

func (p *callAPIProxy) Snapshot(login core.LoginRef) (calls.Snapshot, bool) {
	return p.mgr.Snapshot(login)
}

// handleCallFinished records a terminal SIP call result, updates non-roster
// caller stats/digest state, and decides whether to post a direct management
// notice (known contacts and outbound failures) or leave it to the digest
// (non-roster and withheld/withheld-like inbound calls).
func (x *callsExt) handleCallFinished(ctx context.Context, loginID networkid.UserLoginID, res core.CallResult) {
	if x == nil || x.br == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ul := x.br.GetCachedUserLoginByID(loginID)
	if ul == nil {
		return
	}
	inbound := res.Direction == "inbound"
	remote := strings.TrimSpace(res.RemoteE164)
	if inbound && remote == "" {
		// Withheld or malformed caller number: never write into call history,
		// count it in the next digest instead.
		x.recordCallDigest(loginID, res, false)
		return
	}
	if remote == "" {
		if res.ManagementText != "" && !inbound {
			x.notifyCallMgmt(loginID, res.ManagementText)
		}
		return
	}
	if !phone.IsE164(remote) {
		x.log.Warn().Str("login_id", string(loginID)).Str("remote", remote).
			Str("outcome", res.Outcome).Msg("Ignoring non-E.164 call result")
		if res.ManagementText != "" && !inbound {
			x.notifyCallMgmt(loginID, res.ManagementText)
		}
		return
	}
	entry, ok := sipCallHistoryEntry(res, remote)
	if !ok {
		return
	}
	inRoster, _ := callerInRoster(ul, remote)
	nonRoster := inbound && !inRoster
	_ = updateCallHistory(ctx, ul, entry, func(meta *LoginMetadata) {
		if nonRoster {
			touchCallerStat(meta, remote, res.StartedAt, res.EndedAt)
		}
	})
	if nonRoster {
		x.recordCallDigest(loginID, res, true)
	}
	if res.ManagementText != "" && (!inbound || inRoster) {
		x.notifyCallMgmt(loginID, res.ManagementText)
	}
}

// callerInRoster reports whether number is in the login's loaded XMPP roster.
// The bool result is true when the roster has been loaded at least once.
func callerInRoster(ul *bridgev2.UserLogin, number string) (inRoster, loaded bool) {
	if ul == nil || number == "" {
		return false, false
	}
	client, _ := ul.Client.(*MyNetworkClient)
	if client == nil {
		return false, false
	}
	jid := number + "@cheogram.com"
	client.rosterMu.RLock()
	loaded = client.rosterLoaded || len(client.rosterItems) > 0
	inRoster = client.rosterItems[jid]
	client.rosterMu.RUnlock()
	return inRoster, loaded
}

// sipCallHistoryEntry converts a terminal core call result into a bounded
// history entry. Only valid E.164 numbers are accepted.
func sipCallHistoryEntry(res core.CallResult, remote string) (CallHistoryEntry, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" || !phone.IsE164(remote) {
		return CallHistoryEntry{}, false
	}
	direction := "incoming"
	if res.Direction == "outbound" {
		direction = "outgoing"
	}
	started := res.StartedAt
	if started.IsZero() {
		started = res.EndedAt
	}
	if started.IsZero() {
		started = time.Now()
	}
	return CallHistoryEntry{
		Number:          remote,
		Direction:       direction,
		Status:          sipCallHistoryStatus(res.Direction, res.Outcome),
		StartedAt:       started,
		DurationSeconds: res.DurationSeconds,
	}, true
}

// sipCallHistoryStatus maps a core outcome to a concise history status.
func sipCallHistoryStatus(direction, outcome string) string {
	switch outcome {
	case "answered":
		return "completed"
	case "timeout":
		if direction == "inbound" {
			return "missed"
		}
		return "no answer"
	case "cancelled":
		if direction == "inbound" {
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
	if outcome == "" {
		return "ended"
	}
	return outcome
}
