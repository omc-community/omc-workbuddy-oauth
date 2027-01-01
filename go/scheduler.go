package main

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func isWorkBuddyProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case credentialProvider, siteWorkBuddyAI:
		return true
	default:
		return false
	}
}

func isWorkBuddyCandidate(cand pluginapi.SchedulerAuthCandidate) bool {
	if isWorkBuddyProvider(cand.Provider) {
		return true
	}
	if cand.Attributes != nil && isWorkBuddyProvider(cand.Attributes["provider"]) {
		return true
	}
	if cand.Metadata != nil {
		for _, key := range []string{"provider", "type", "oauth_provider"} {
			if value, ok := cand.Metadata[key].(string); ok && isWorkBuddyProvider(value) {
				return true
			}
		}
	}
	return false
}

// handleSchedulerPick implements CPA's scheduler.pick callback:
//   - Normalizes req.Model identically to executor.go so per-(authID, model)
//     keys match across execution, scheduling, and manual unban.
//   - Places every WorkBuddy candidate with cooldown_until > now into
//     ExcludeCandidates, leaving other models on the same account unaffected.
//   - When at least one uncooled candidate (WorkBuddy or another provider)
//     remains, returns Handled=false with ExcludeCandidates so CPA's native
//     selector handles priority tiers, round-robin, and session continuity.
//   - When every candidate belongs to WorkBuddy and all are cooling down,
//     returns Handled=true, Reject=true, HTTP 429, and the shortest remaining
//     cooldown in whole seconds (at least 1s).
// schedulerPickResponse mirrors the modern CPA pluginapi.SchedulerPickResponse
// JSON wire contract (including ExcludeCandidates, RejectHTTPStatus, and
// RejectRetryAfterSeconds) without requiring a newer go.mod SDK version.
type schedulerPickResponse struct {
	AuthID                  string   `json:"AuthID,omitempty"`
	DelegateBuiltin         string   `json:"DelegateBuiltin,omitempty"`
	Handled                 bool     `json:"Handled"`
	Reject                  bool     `json:"Reject,omitempty"`
	RejectReason            string   `json:"RejectReason,omitempty"`
	RejectCode              string   `json:"RejectCode,omitempty"`
	RejectHTTPStatus        int      `json:"RejectHTTPStatus,omitempty"`
	RejectRetryAfterSeconds int      `json:"RejectRetryAfterSeconds,omitempty"`
	ExcludeCandidates       []string `json:"ExcludeCandidates,omitempty"`
}

func handleSchedulerPick(raw []byte) (schedulerPickResponse, error) {
	var req pluginapi.SchedulerPickRequest
	if err := unmarshal(raw, &req); err != nil {
		return schedulerPickResponse{}, err
	}
	if len(req.Candidates) == 0 {
		return schedulerPickResponse{Handled: false}, nil
	}
	model := normalizeCooldownModel(req.Model)
	if model == "" {
		return schedulerPickResponse{Handled: false}, nil
	}

	now := cooldownNow().UTC()
	var (
		excluded         []string
		seenExcluded     = make(map[string]struct{})
		earliestUntil    time.Time
		wbCandidates     int
		availableWB      int
		hasOtherProvider bool
	)

	for _, cand := range req.Candidates {
		if !isWorkBuddyCandidate(cand) {
			hasOtherProvider = true
			continue
		}
		wbCandidates++
		id := strings.TrimSpace(cand.ID)
		if id == "" {
			availableWB++
			continue
		}
		if until, active := activeCooldownUntil(id, model, now); active {
			if _, dup := seenExcluded[id]; !dup {
				seenExcluded[id] = struct{}{}
				excluded = append(excluded, id)
			}
			if earliestUntil.IsZero() || until.Before(earliestUntil) {
				earliestUntil = until
			}
			continue
		}
		availableWB++
	}

	if wbCandidates == 0 || len(excluded) == 0 {
		return schedulerPickResponse{Handled: false}, nil
	}
	if availableWB > 0 || hasOtherProvider {
		return schedulerPickResponse{
			Handled:           false,
			ExcludeCandidates: excluded,
		}, nil
	}

	remaining := earliestUntil.Sub(now)
	retryAfter := int(math.Ceil(remaining.Seconds()))
	if retryAfter < 1 {
		retryAfter = 1
	}
	return schedulerPickResponse{
		Handled:                 true,
		Reject:                  true,
		RejectCode:              "rate_limit_exceeded",
		RejectHTTPStatus:        http.StatusTooManyRequests,
		RejectRetryAfterSeconds: retryAfter,
		RejectReason: fmt.Sprintf(
			"all WorkBuddy accounts are cooling down for model %s; earliest recovery at %s (retry after %ds)",
			model, earliestUntil.UTC().Format(time.RFC3339), retryAfter,
		),
	}, nil
}
