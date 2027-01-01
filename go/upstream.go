package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// The provider reports the outcome of this attempt. CPA alone chooses the
// next credential or provider and applies its retry and cooldown policies.
type upstreamResponse struct {
	authID     string
	credential credential
	model      string
	status     int
	headers    http.Header
}

// A stream may carry a WorkBuddy envelope or an OpenAI-style refusal, even
// after the first content event. Read it alongside usage in a single pass.
type chunkMetadata struct {
	chatEnvelope
	Type    string          `json:"type"`
	Choices json.RawMessage `json:"choices"`
	Error   *struct {
		chatEnvelope
		InternalCode json.RawMessage `json:"internal_code"`
		Type         string          `json:"type"`
		Data         chatEnvelope    `json:"data"`
	} `json:"error"`
	Usage json.RawMessage `json:"usage"`
}

type chatEnvelope struct {
	apiEnvelope
	RequestID string `json:"requestId"`
	TraceID   string `json:"request_id"`
}

func structuredErrorStatus(code string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_request_error":
		return http.StatusBadRequest, true
	case "authentication_error":
		return http.StatusUnauthorized, true
	case "permission_error":
		return http.StatusForbidden, true
	case "rate_limit_error":
		return http.StatusTooManyRequests, true
	case "overloaded_error":
		return http.StatusServiceUnavailable, true
	default:
		return 0, false
	}
}

func (c chunkMetadata) refusal() (code, message, requestID string) {
	code, message = c.code(), c.message()
	requestID = firstNonEmpty(c.RequestID, c.TraceID)
	if e := c.Error; e != nil {
		// A wrapper can carry an HTTP status or a generic error name. Prefer
		// WorkBuddy's five-digit codes, then recognized structured error types,
		// before falling back to any other non-zero code.
		code = ""
		var knownType, fallback string
		for _, candidate := range []string{(apiEnvelope{Code: e.InternalCode}).code(), e.Data.code(), e.code(), e.Type, c.code()} {
			if candidate == "" || candidate == "0" {
				continue
			}
			if n, err := strconv.Atoi(candidate); err == nil && n >= 10000 && n <= 99999 {
				code = candidate
				break
			}
			if knownType == "" {
				if _, ok := structuredErrorStatus(candidate); ok {
					knownType = candidate
				}
			}
			if fallback == "" {
				fallback = candidate
			}
		}
		if code == "" {
			code = firstNonEmpty(knownType, fallback)
		}
		message = firstNonEmpty(e.Data.message(), e.message(), message)
		requestID = firstNonEmpty(requestID, e.RequestID, e.TraceID, e.Data.RequestID, e.Data.TraceID)
	}
	return code, message, requestID
}

func (c chunkMetadata) hasError() bool {
	code, message, _ := c.refusal()
	return (code != "" && code != "0") || message != ""
}

// isChannelCheckRefusal reports a WorkBuddy 11128 channel-check refusal rather
// than a structural "first message is not system prompt" error.
func (c chunkMetadata) isChannelCheckRefusal() bool {
	code, message, _ := c.refusal()
	return code == "11128" && !strings.Contains(strings.ToLower(message), "first message is not system prompt")
}

func isChannelCheckBody(body []byte) bool {
	var reply chunkMetadata
	if json.Unmarshal(bytes.TrimSpace(body), &reply) != nil {
		return false
	}
	return reply.isChannelCheckRefusal()
}

func (r upstreamResponse) httpFailure(body []byte) error {
	var reply chunkMetadata
	_ = json.Unmarshal(body, &reply)
	if r.status >= 300 && reply.Error == nil && reply.code() == "" && reply.message() == "" {
		text := strings.TrimSpace(string(body))
		if len(text) > 400 {
			text = text[:400]
		}
		reply.Msg = &text
	}
	return r.classify(reply)
}

var traceID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func refusalMessage(site, code string, status int, requestID, message string) string {
	detail := code
	if status > 0 {
		detail += fmt.Sprintf(", upstream HTTP %d", status)
	}
	if traceID.MatchString(requestID) {
		detail += ", request ID " + requestID
	}
	return site + " (" + detail + "): " + firstNonEmpty(message, "request refused")
}

// resetInstant is the moment a frequency limit says the allowance comes back.
// WorkBuddy writes it as a wall clock carrying its own offset, in either
// language: "your usage will reset at 2026-11-02 19:17:02 UTC+8" or
// "2026-11-09 21:01:11 UTC+8 重置". A wall clock without an offset is not read at
// all: the same digits mean sixteen different instants, and guessing one would
// rest a model for hours the account never asked for.
var resetInstant = regexp.MustCompile(`(\d{4})-(\d{2})-(\d{2})[ T](\d{2}):(\d{2}):(\d{2})\s*(?:UTC|GMT)\s*([+-])(\d{1,2})(?::?(\d{2}))?`)

// maxResetHint bounds what a message can ask for. WorkBuddy's windows run to a
// plan cycle, so a limit can legitimately sit weeks out; anything past a month
// is a misread date, and resting a model that long on a misread costs requests.
const maxResetHint = 31 * 24 * time.Hour

// retryDeadline returns the exact upstream unfreeze instant stated in either
// the Retry-After header (delta seconds or HTTP-date) or a fixed-offset reset
// timestamp in the error message. The bool distinguishes an explicit upstream
// deadline from an absent/unparseable one so fallback windows are never treated
// as upstream-stated deadlines.
func retryDeadline(headers http.Header, message string, now time.Time) (time.Time, bool) {
	if headers != nil {
		if value := strings.TrimSpace(headers.Get("Retry-After")); value != "" {
			if seconds, err := strconv.Atoi(value); err == nil {
				if seconds > 0 {
					return now.Add(time.Duration(seconds) * time.Second).UTC(), true
				}
				return time.Time{}, false
			}
			if at, err := http.ParseTime(value); err == nil {
				if at.After(now) {
					return at.UTC(), true
				}
				return time.Time{}, false
			}
		}
	}
	return resetDeadline(message, now)
}

// retryHint is how long a limit still runs, in whole seconds, or 0 when nothing
// says. A Retry-After WorkBuddy sends is machine-stated and wins; otherwise the
// instant its message names is read.
func retryHint(headers http.Header, message string, now time.Time) int {
	at, ok := retryDeadline(headers, message, now)
	if !ok {
		return 0
	}
	wait := at.Sub(now)
	if wait <= 0 {
		return 0
	}
	if seconds := int(wait / time.Second); seconds > 0 {
		return seconds
	}
	return 1
}

// resetDeadline parses the exact fixed-offset unfreeze instant embedded in
// WorkBuddy's limit message, rejecting past instants or dates beyond maxResetHint.
func resetDeadline(message string, now time.Time) (time.Time, bool) {
	m := resetInstant.FindStringSubmatch(message)
	if m == nil {
		return time.Time{}, false
	}
	hours, err := strconv.Atoi(m[8])
	if err != nil {
		return time.Time{}, false
	}
	minutes := 0
	if m[9] != "" {
		if minutes, err = strconv.Atoi(m[9]); err != nil {
			return time.Time{}, false
		}
	}
	offset := time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute
	if m[7] == "-" {
		offset = -offset
	}
	// ParseInLocation rejects a wall clock no zone can hold (month 13, minute
	// 61), which keeps a stray digit string from becoming a deadline.
	zone := time.FixedZone("", int(offset/time.Second))
	wall := m[1] + "-" + m[2] + "-" + m[3] + " " + m[4] + ":" + m[5] + ":" + m[6]
	at, err := time.ParseInLocation("2006-01-02 15:04:05", wall, zone)
	if err != nil {
		return time.Time{}, false
	}
	wait := at.Sub(now)
	if wait <= 0 || wait > maxResetHint {
		return time.Time{}, false
	}
	return at.UTC(), true
}

// resetHint is how long a limit's message says it lasts, in whole seconds, or 0
// when the message names no instant still ahead of now.
func resetHint(message string, now time.Time) int {
	at, ok := resetDeadline(message, now)
	if !ok {
		return 0
	}
	wait := at.Sub(now)
	if seconds := int(wait / time.Second); seconds > 0 {
		return seconds
	}
	return 1
}

// foldLimitText lowercases and collapses whitespace so upstream wording is
// matched without depending on case or spacing.
func foldLimitText(message string) string {
	return strings.ToLower(strings.Join(strings.Fields(message), " "))
}

// quotaExhaustedFingerprints are the words that mark a 24h quota exhaustion
// rather than a transient throttle. Any hit keeps the conservative
// quota_exhausted classification.
var quotaExhaustedFingerprints = []string{
	"usage exceeds frequency limit",
	"reset at",
	"quota",
	"credits",
}

// isShortRateLimitCooldown applies the positive whitelist that decides whether a
// cooldown-triggering failure is a short 429 rate limit rather than a 24h quota
// exhaustion. It returns true only when every condition holds:
//   - the effective HTTP status is 429;
//   - the WorkBuddy business code is not 14018 (its frequency-limit code);
//   - the raw refusal message contains "too many requests" after case folding
//     and whitespace collapsing, or the structured error code is
//     rate_limit_error;
//   - the raw message carries none of the quota-exhaustion fingerprints
//     (usage exceeds frequency limit / reset at / quota / credits);
//   - no explicit upstream deadline (Retry-After header or reset instant) reaches
//     beyond the short rate-limit window.
//
// Everything else (14018, explicit reset instants, other cooldown_status_codes
// such as a custom 503, and unknown 429 bodies) conservatively keeps the legacy
// quota_exhausted 24h treatment.
func isShortRateLimitCooldown(effective int, code, rawMessage string, hasUpstreamDeadline bool, upstreamUntil, now time.Time) bool {
	if effective != http.StatusTooManyRequests {
		return false
	}
	normalizedCode := strings.ToLower(strings.TrimSpace(code))
	if normalizedCode == "14018" {
		return false
	}
	if hasUpstreamDeadline && upstreamUntil.Sub(now) > rateLimitCooldownDuration() {
		return false
	}
	folded := foldLimitText(rawMessage)
	for _, marker := range quotaExhaustedFingerprints {
		if strings.Contains(folded, marker) {
			return false
		}
	}
	if normalizedCode == "rate_limit_error" {
		return true
	}
	return strings.Contains(folded, "too many requests")
}

func (r upstreamResponse) classify(reply chunkMetadata) error {
	c, status := r.credential, r.status
	site, ok := siteFor(c.Site)
	if !ok {
		site = siteSpec{Name: "WorkBuddy"}
	}
	code, message, requestID := reply.refusal()
	// rawRefusalMessage keeps the message exactly as the upstream refusal stated
	// it, before any fallback wording is synthesized below. Cooldown
	// classification must only trust this raw text.
	rawRefusalMessage := message
	switch code {
	case "11128":
		// A channel refusal does not invalidate the request for other providers.
		// Only a known payload error justifies stopping the whole request.
		if !strings.Contains(strings.ToLower(message), "first message is not system prompt") {
			return pluginabi.NewError("forbidden", refusalMessage(site.Name, code, status, requestID, message), http.StatusForbidden)
		}
		fallthrough
	case "11133", "11159":
		return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, refusalMessage(site.Name, code, status, requestID, message), http.StatusBadRequest)
	case "11140":
		failure := pluginabi.NewError("restricted", refusalMessage(site.Name, code, status, requestID, message), http.StatusForbidden)
		failure.CredentialScoped = true
		return failure
	case "11166":
		denyModel(c, r.model, "")
		return pluginabi.NewError("unknown_model", refusalMessage(site.Name, code, status, requestID, message), http.StatusBadRequest)
	}
	if message == "" {
		if status >= 200 && status < 300 {
			message = "request refused"
		} else {
			message = http.StatusText(status)
		}
	}
	if code == "10085" {
		message = "WorkBuddy refused this client's identity (10085): " + message
	}
	// A plan that does not include a model says nothing about the request: the
	// model is hidden from this account's list, and the credential stays healthy.
	// The code is the contract, not the words: CPA reads "unknown_model" as this
	// credential not having the model, so the request falls through to another
	// credential or provider. A code it does not know would end the request.
	if model, plan, ok := refusedModel(message); ok {
		denyModel(c, model, plan)
		who := ""
		if plan != "" {
			who = " (" + plan + ")"
		}
		return pluginabi.NewError("unknown_model",
			fmt.Sprintf("%s: %s is not available for your plan%s; the model is hidden from this credential's list", site.Name, model, who),
			http.StatusBadRequest)
	}
	// A WorkBuddy business code can override the transport status; generic
	// structured error types only recover status when upstream answered 2xx
	// (or without an HTTP status).
	effective := status
	normalizedCode := strings.ToLower(strings.TrimSpace(code))
	switch normalizedCode {
	case "11153", "11158":
		effective = http.StatusForbidden
	case "14018":
		effective = http.StatusTooManyRequests
	case "10085":
		effective = http.StatusBadRequest
	}
	if effective == 0 || (effective >= 200 && effective < 300) {
		if mapped, ok := structuredErrorStatus(normalizedCode); ok {
			effective = mapped
		} else if strings.Contains(strings.ToLower(message), "prompt is too long") {
			effective = http.StatusBadRequest
		}
	}
	if effective == 0 {
		effective = http.StatusBadGateway
	}
	if isCooldownStatusCode(effective) {
		now := cooldownNow()
		upstreamUntil, hasUpstreamDeadline := retryDeadline(r.headers, message, now)
		reason := cooldownReasonQuotaExhausted
		if isShortRateLimitCooldown(effective, code, rawRefusalMessage, hasUpstreamDeadline, upstreamUntil, now) {
			reason = cooldownReasonRateLimit
		}
		recordModelCooldownEvent(cooldownEvent{
			AuthID:              r.authID,
			Model:               r.model,
			Site:                c.Site,
			StatusCode:          effective,
			BusinessCode:        code,
			UpstreamUntil:       upstreamUntil,
			HasUpstreamDeadline: hasUpstreamDeadline,
			Reason:              reason,
			Now:                 now,
		})
		// CPA anti-lockout: track the full cooldown in the plugin and enforce it
		// via scheduler.pick, while reporting a minimal model-scoped transient 429
		// (RetryAfterSeconds=1, CredentialScoped=false) to CPA. CPA takes the
		// transient model-level path (no Quota.Exceeded, no backoff escalation),
		// immediately fails over to another uncooled account, and never stays
		// locked after a manual single-model unban.
		errMsg := site.Name + " is limiting this model: " + message
		if effective != http.StatusTooManyRequests {
			errMsg = fmt.Sprintf("%s is cooling down this model (upstream HTTP %d): %s", site.Name, effective, message)
		}
		err := pluginabi.NewError(pluginabi.ErrorCodeTransientRateLimit, errMsg, http.StatusTooManyRequests)
		err.RetryAfterSeconds = 1
		err.CredentialScoped = false
		return err
	}
	switch {
	case effective == http.StatusUnauthorized:
		return pluginabi.NewError("reauth_required", site.Name+" sign-in has expired; sign in again", http.StatusUnauthorized)
	case effective == http.StatusPaymentRequired:
		return pluginabi.NewError("payment_required", site.Name+": credits are spent: "+message, effective)
	case effective == http.StatusForbidden:
		return pluginabi.NewError("forbidden", site.Name+": "+message, effective)
	case effective == http.StatusTooManyRequests:
		// Reached only when 429 was explicitly removed from cooldown_status_codes.
		err := pluginabi.NewError("rate_limited", site.Name+" is limiting this model: "+message, effective)
		err.RetryAfterSeconds = retryHint(r.headers, message, cooldownNow())
		return err
	case effective == http.StatusServiceUnavailable && normalizedCode == "overloaded_error":
		err := pluginabi.NewError("upstream_error", site.Name+" upstream failed: "+message, http.StatusServiceUnavailable)
		err.RetryAfterSeconds = retryHint(r.headers, message, cooldownNow())
		return err
	case effective >= 500:
		return pluginabi.NewError("upstream_error", site.Name+" upstream failed: "+message, http.StatusBadGateway)
	case effective == http.StatusNotFound:
		return pluginabi.NewError("not_found", site.Name+": "+message, effective)
	case effective >= 300 && effective < 500:
		if strings.Contains(strings.ToLower(message), "prompt is too long") {
			message = "the prompt is longer than this model takes: " + message
		}
		if effective == http.StatusBadRequest && normalizedCode == "invalid_request_error" {
			return pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, site.Name+": "+message, effective)
		}
		return pluginabi.NewError("invalid_request", site.Name+": "+message, effective)
	default:
		return pluginabi.NewError("upstream_error", site.Name+": "+message, http.StatusBadGateway)
	}
}
