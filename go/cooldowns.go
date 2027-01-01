package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Per-(authID, model) cooldown and 24h quota-reset state machine.
//
// State is persisted in CPA's auth directory under a non-.json filename so CPA's
// credential watcher never mistakes it for an auth file (mirroring denials.go).
// Only sanitized operational metadata (timestamps, status/business codes, source
// tags, site id) is stored; no OAuth tokens, cookies, API keys or raw payloads
// are ever written.
const (
	cooldownsFileName                = ".workbuddy-oauth-cooldowns.state"
	cooldownStoreVersion             = 1
	cooldownSourceUpstreamRetryAfter = "upstream_retry_after"
	cooldownSourceDefault24h         = "default_24h"
	cooldownSourceShortRateLimit     = "short_rate_limit"
	cooldownReasonRateLimit          = "rate_limit"
	cooldownReasonQuotaExhausted     = "quota_exhausted"
	cooldownIdleRetention            = 30 * 24 * time.Hour
)

type cooldownRecord struct {
	Site                      string    `json:"site,omitempty"`
	CooldownUntil             time.Time `json:"cooldown_until,omitempty"`
	CooldownSource            string    `json:"cooldown_source,omitempty"`
	CooldownReason            string    `json:"cooldown_reason,omitempty"`
	StatusCode                int       `json:"status_code,omitempty"`
	BusinessCode              string    `json:"business_code,omitempty"`
	QuotaResetAt              time.Time `json:"quota_reset_at,omitempty"`
	AwaitingPostCooldownReset bool      `json:"awaiting_post_cooldown_reset,omitempty"`
	LastSuccessAt             time.Time `json:"last_success_at,omitempty"`
	LastCooldownAt            time.Time `json:"last_cooldown_at,omitempty"`
	UpdatedAt                 time.Time `json:"updated_at,omitempty"`
}

// normalizeCooldownReason maps any stored or empty reason onto the two known
// classes. Records written before cooldown_reason existed (and any empty value)
// are treated as quota_exhausted, preserving the legacy 24h semantics.
func normalizeCooldownReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case cooldownReasonRateLimit:
		return cooldownReasonRateLimit
	default:
		return cooldownReasonQuotaExhausted
	}
}

type cooldownStore struct {
	Version  int                                  `json:"version"`
	Accounts map[string]map[string]cooldownRecord `json:"accounts"`
}

// Lock ordering: always acquire cooldownFileMu before cooldownMu (never reverse).
var (
	cooldownFileMu     sync.Mutex
	cooldownMu         sync.Mutex
	cooldowns          = map[string]map[string]cooldownRecord{}
	cooldownsLoadedDir string
	cooldownNow        = time.Now
)

// normalizeCooldownModel matches executor.go's model normalization so scheduler.pick,
// executor accounting, and management clear operations always address the same key.
func normalizeCooldownModel(model string) string {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	return strings.TrimSpace(trimModelPrefix(trimmed))
}

func normalizeCooldownSite(site string) string {
	switch strings.ToLower(strings.TrimSpace(site)) {
	case siteWorkBuddy:
		return siteWorkBuddy
	case siteWorkBuddyAI:
		return siteWorkBuddyAI
	default:
		return ""
	}
}

func sanitizeBusinessCode(code string) string {
	c := strings.TrimSpace(code)
	if c == "" || len(c) > 48 {
		return ""
	}
	for _, r := range c {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return ""
		}
	}
	return c
}

func cooldownFilePath() string {
	dir := strings.TrimSpace(knownAuthDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, cooldownsFileName)
}

func recordWorthKeeping(rec cooldownRecord, now time.Time) bool {
	if rec.CooldownUntil.After(now) || rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.IsZero() {
		return true
	}
	if !rec.LastSuccessAt.IsZero() {
		ref := rec.UpdatedAt
		if ref.IsZero() {
			ref = rec.LastSuccessAt
		}
		return now.Sub(ref) <= cooldownIdleRetention
	}
	return false
}

// mergeCooldownStoreLocked merges disk state into memory without overwriting
// newer in-memory transitions. Caller must hold cooldownMu.
func mergeCooldownStoreLocked(store cooldownStore, now time.Time) {
	for rawAuthID, models := range store.Accounts {
		authID := strings.TrimSpace(rawAuthID)
		if authID == "" {
			continue
		}
		for rawModel, rec := range models {
			model := normalizeCooldownModel(rawModel)
			if model == "" || !recordWorthKeeping(rec, now) {
				continue
			}
			rec.Site = normalizeCooldownSite(rec.Site)
			rec.BusinessCode = sanitizeBusinessCode(rec.BusinessCode)
			rec.CooldownReason = normalizeCooldownReason(rec.CooldownReason)
			if cooldowns[authID] == nil {
				cooldowns[authID] = map[string]cooldownRecord{}
			}
			if existing, ok := cooldowns[authID][model]; ok {
				if existing.UpdatedAt.After(rec.UpdatedAt) {
					continue
				}
				if existing.UpdatedAt.Equal(rec.UpdatedAt) && existing.CooldownUntil.After(rec.CooldownUntil) {
					continue
				}
			}
			cooldowns[authID][model] = rec
		}
	}
}

// loadCooldowns lazily reads persisted state from the current auth directory.
// Safe to call repeatedly; reloads automatically if authDir was discovered later.
func loadCooldowns() {
	path := cooldownFilePath()
	if path == "" {
		return
	}
	cooldownFileMu.Lock()
	defer cooldownFileMu.Unlock()

	cooldownMu.Lock()
	alreadyLoaded := cooldownsLoadedDir == path
	cooldownMu.Unlock()
	if alreadyLoaded {
		return
	}

	var store cooldownStore
	loaded := false
	if raw, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(raw, &store) == nil {
			loaded = true
		}
	}

	now := cooldownNow()
	cooldownMu.Lock()
	cooldownsLoadedDir = path
	if loaded {
		mergeCooldownStoreLocked(store, now)
	}
	cooldownMu.Unlock()
}

// snapshotCooldownStoreLocked copies all retained records for persistence.
// Caller must hold cooldownFileMu and must NOT hold cooldownMu.
func snapshotCooldownStoreLocked(now time.Time) cooldownStore {
	store := cooldownStore{
		Version:  cooldownStoreVersion,
		Accounts: map[string]map[string]cooldownRecord{},
	}
	cooldownMu.Lock()
	for authID, models := range cooldowns {
		for model, rec := range models {
			if !recordWorthKeeping(rec, now) {
				continue
			}
			if store.Accounts[authID] == nil {
				store.Accounts[authID] = map[string]cooldownRecord{}
			}
			store.Accounts[authID][model] = rec
		}
	}
	cooldownMu.Unlock()
	return store
}

// writeCooldownsLocked atomically replaces path with 0600 permissions.
// Caller must hold cooldownFileMu and must NOT hold cooldownMu.
func writeCooldownsLocked(path string, store cooldownStore) bool {
	if len(store.Accounts) == 0 {
		err := os.Remove(path)
		return err == nil || os.IsNotExist(err)
	}
	raw, err := json.Marshal(store)
	if err != nil {
		return false
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	tmp, err := os.CreateTemp(dir, cooldownsFileName+".*")
	if err != nil {
		return false
	}
	name := tmp.Name()
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(name)
		return false
	}
	if err = os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return false
	}
	if err = os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return false
	}
	return true
}

func saveCooldowns() {
	path := cooldownFilePath()
	if path == "" {
		return
	}
	cooldownFileMu.Lock()
	defer cooldownFileMu.Unlock()
	store := snapshotCooldownStoreLocked(cooldownNow())
	writeCooldownsLocked(path, store)
}

// cooldownEvent carries one upstream cooldown transition into the
// per-(authID, model) state machine.
type cooldownEvent struct {
	AuthID              string
	Model               string
	Site                string
	StatusCode          int
	BusinessCode        string
	UpstreamUntil       time.Time
	HasUpstreamDeadline bool
	Reason              string
	Now                 time.Time
}

// recordModelCooldown applies a quota_exhausted cooldown transition (24h
// fallback or explicit upstream deadline), preserving the legacy signature and
// semantics for callers and tests.
func recordModelCooldown(authID, model, site string, statusCode int, businessCode string, upstreamUntil time.Time, hasUpstreamDeadline bool, now time.Time) cooldownRecord {
	return recordModelCooldownEvent(cooldownEvent{
		AuthID:              authID,
		Model:               model,
		Site:                site,
		StatusCode:          statusCode,
		BusinessCode:        businessCode,
		UpstreamUntil:       upstreamUntil,
		HasUpstreamDeadline: hasUpstreamDeadline,
		Reason:              cooldownReasonQuotaExhausted,
		Now:                 now,
	})
}

// recordModelCooldownEvent applies a cooldown transition when upstream returns a
// status matching cooldown_status_codes. Two classes are tracked and kept
// orthogonal to cooldown_source:
//   - quota_exhausted (the legacy default): an explicit upstream deadline
//     (Retry-After / 14018 reset instant) syncs cooldown_until monotonically
//     (extends if later, never shortens) with source="upstream_retry_after";
//     otherwise cooldown_until = now + cooldown_hours with source="default_24h".
//     Always sets awaiting_post_cooldown_reset = true.
//   - rate_limit: a short plain-429 throttle. Uses the short Retry-After
//     deadline when present (source="upstream_retry_after") or else
//     now + rate_limit_cooldown_minutes with source="short_rate_limit". Never
//     sets awaiting_post_cooldown_reset and never touches quota_reset_at.
//
// Both classes obey max(existingActiveCooldownUntil, candidateUntil): an active
// cooldown is never shortened and quota_exhausted is never downgraded to
// rate_limit; an active rate_limit is upgraded when a quota_exhausted event
// arrives with a longer deadline.
func recordModelCooldownEvent(ev cooldownEvent) cooldownRecord {
	authID := strings.TrimSpace(ev.AuthID)
	model := normalizeCooldownModel(ev.Model)
	if authID == "" || model == "" {
		return cooldownRecord{}
	}
	loadCooldowns()
	now := ev.Now
	if now.IsZero() {
		now = cooldownNow()
	}
	nowUTC := now.UTC()
	cleanSite := normalizeCooldownSite(ev.Site)
	cleanCode := sanitizeBusinessCode(ev.BusinessCode)
	reason := normalizeCooldownReason(ev.Reason)

	cooldownMu.Lock()
	if cooldowns[authID] == nil {
		cooldowns[authID] = map[string]cooldownRecord{}
	}
	rec := cooldowns[authID][model]
	inCooldown := rec.CooldownUntil.After(nowUTC)
	existingReason := normalizeCooldownReason(rec.CooldownReason)

	// Candidate deadline for this event. A rate_limit uses the configured short
	// window; quota_exhausted falls back to cooldown_hours.
	var candidateUntil time.Time
	candidateSource := ""
	if ev.HasUpstreamDeadline && ev.UpstreamUntil.After(nowUTC) {
		candidateUntil = ev.UpstreamUntil.UTC()
		candidateSource = cooldownSourceUpstreamRetryAfter
	} else if reason == cooldownReasonRateLimit {
		candidateUntil = nowUTC.Add(rateLimitCooldownDuration())
		candidateSource = cooldownSourceShortRateLimit
	} else {
		candidateUntil = nowUTC.Add(cooldownDuration())
		candidateSource = cooldownSourceDefault24h
	}

	if !inCooldown {
		if !candidateUntil.IsZero() {
			rec.CooldownUntil = candidateUntil
			rec.CooldownSource = candidateSource
		}
		rec.CooldownReason = reason
	} else {
		// Active cooldown: never shorten, never downgrade quota_exhausted.
		if candidateUntil.After(rec.CooldownUntil) {
			rec.CooldownUntil = candidateUntil
			rec.CooldownSource = candidateSource
		}
		if existingReason == cooldownReasonQuotaExhausted || reason == cooldownReasonQuotaExhausted {
			rec.CooldownReason = cooldownReasonQuotaExhausted
		} else {
			rec.CooldownReason = cooldownReasonRateLimit
		}
	}

	// Only a quota_exhausted transition arms the post-cooldown quota-reset
	// tracking; a short rate limit never does and never touches quota_reset_at.
	if reason == cooldownReasonQuotaExhausted {
		rec.AwaitingPostCooldownReset = true
	}
	rec.StatusCode = ev.StatusCode
	rec.BusinessCode = cleanCode
	if cleanSite != "" {
		rec.Site = cleanSite
	}
	rec.LastCooldownAt = nowUTC
	rec.UpdatedAt = nowUTC
	cooldowns[authID][model] = rec
	cooldownMu.Unlock()

	saveCooldowns()
	return rec
}

// recordModelSuccess applies the 24h quota-reset tracking state machine on a
// verified upstream 2xx non-refusal response:
//   - Branch A (first success after cooldown expiry or manual unban):
//     if not actively cooled and awaiting_post_cooldown_reset is true,
//     sets quota_reset_at = now + cooldown_hours, clears expired cooldown_until,
//     and sets awaiting_post_cooldown_reset = false.
//   - Branch B (first success at or after quota_reset_at):
//     otherwise if quota_reset_at is set and now >= quota_reset_at,
//     sets quota_reset_at = now + cooldown_hours.
//   - Branch C (normal call inside reset window):
//     if not actively cooled and now < quota_reset_at, preserves quota_reset_at
//     and updates last_success_at.
func recordModelSuccess(authID, model, site string, now time.Time) cooldownRecord {
	authID = strings.TrimSpace(authID)
	model = normalizeCooldownModel(model)
	if authID == "" || model == "" {
		return cooldownRecord{}
	}
	loadCooldowns()
	if now.IsZero() {
		now = cooldownNow()
	}
	nowUTC := now.UTC()
	cleanSite := normalizeCooldownSite(site)

	cooldownMu.Lock()
	if cooldowns[authID] == nil {
		cooldowns[authID] = map[string]cooldownRecord{}
	}
	rec := cooldowns[authID][model]
	inCooldown := rec.CooldownUntil.After(nowUTC)

	if !inCooldown {
		if !rec.CooldownUntil.IsZero() {
			rec.CooldownUntil = time.Time{}
			rec.CooldownSource = ""
		}
		if rec.AwaitingPostCooldownReset {
			// Branch A: first success after cooldown lifted.
			rec.QuotaResetAt = nowUTC.Add(cooldownDuration())
			rec.AwaitingPostCooldownReset = false
		} else if !rec.QuotaResetAt.IsZero() && !nowUTC.Before(rec.QuotaResetAt) {
			// Branch B: first success once the tracked reset window has elapsed.
			rec.QuotaResetAt = nowUTC.Add(cooldownDuration())
		}
		// Branch C: inside active reset window -> preserve QuotaResetAt.
	}

	rec.LastSuccessAt = nowUTC
	rec.UpdatedAt = nowUTC
	if cleanSite != "" {
		rec.Site = cleanSite
	}
	cooldowns[authID][model] = rec
	cooldownMu.Unlock()

	saveCooldowns()
	return rec
}

// clearModelCooldown manually lifts cooldown_until for a single (authID, model).
// Clearing a quota_exhausted cooldown preserves awaiting_post_cooldown_reset =
// true so the next successful call enters Branch A and establishes
// quota_reset_at = now + cooldown_hours; clearing a short rate_limit cooldown
// does NOT arm that flag.
func clearModelCooldown(authID, model string, now time.Time) (cooldownRecord, bool) {
	authID = strings.TrimSpace(authID)
	model = normalizeCooldownModel(model)
	if authID == "" || model == "" {
		return cooldownRecord{}, false
	}
	loadCooldowns()
	if now.IsZero() {
		now = cooldownNow()
	}
	nowUTC := now.UTC()

	cooldownMu.Lock()
	models := cooldowns[authID]
	if models == nil {
		cooldownMu.Unlock()
		return cooldownRecord{}, false
	}
	rec, ok := models[model]
	if !ok {
		cooldownMu.Unlock()
		return cooldownRecord{}, false
	}
	hadCooldown := !rec.CooldownUntil.IsZero()
	if hadCooldown {
		reason := normalizeCooldownReason(rec.CooldownReason)
		rec.CooldownUntil = time.Time{}
		rec.CooldownSource = ""
		if reason == cooldownReasonQuotaExhausted {
			rec.AwaitingPostCooldownReset = true
		}
		rec.UpdatedAt = nowUTC
		models[model] = rec
	}
	cooldownMu.Unlock()

	if hadCooldown {
		saveCooldowns()
	}
	return rec, hadCooldown
}

// activeCooldownUntil reports whether (authID, model) is currently in active
// cooldown (cooldown_until > now).
func activeCooldownUntil(authID, model string, now time.Time) (time.Time, bool) {
	authID = strings.TrimSpace(authID)
	model = normalizeCooldownModel(model)
	if authID == "" || model == "" {
		return time.Time{}, false
	}
	loadCooldowns()
	if now.IsZero() {
		now = cooldownNow()
	}
	cooldownMu.Lock()
	rec, ok := cooldowns[authID][model]
	cooldownMu.Unlock()
	if !ok || !rec.CooldownUntil.After(now) {
		return time.Time{}, false
	}
	return rec.CooldownUntil, true
}

func cooldownRecordFor(authID, model string) (cooldownRecord, bool) {
	authID = strings.TrimSpace(authID)
	model = normalizeCooldownModel(model)
	if authID == "" || model == "" {
		return cooldownRecord{}, false
	}
	loadCooldowns()
	cooldownMu.Lock()
	rec, ok := cooldowns[authID][model]
	cooldownMu.Unlock()
	return rec, ok
}

func snapshotCooldownMap() map[string]map[string]cooldownRecord {
	loadCooldowns()
	out := make(map[string]map[string]cooldownRecord)
	cooldownMu.Lock()
	for authID, models := range cooldowns {
		copied := make(map[string]cooldownRecord, len(models))
		for model, rec := range models {
			copied[model] = rec
		}
		if len(copied) > 0 {
			out[authID] = copied
		}
	}
	cooldownMu.Unlock()
	return out
}

func resetCooldownState() {
	cooldownFileMu.Lock()
	cooldownMu.Lock()
	cooldowns = map[string]map[string]cooldownRecord{}
	cooldownsLoadedDir = ""
	cooldownMu.Unlock()
	cooldownFileMu.Unlock()
	cooldownNow = time.Now
}
