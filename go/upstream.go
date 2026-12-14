package main

import (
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
	credential credential
	model      string
	status     int
	headers    http.Header
	bridge     *messagesBridge
}

// A stream may carry a WorkBuddy envelope or an OpenAI-style refusal, even
// after the first content event. Read it alongside usage in a single pass.
type chunkMetadata struct {
	chatEnvelope
	Error *struct {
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

func (c chunkMetadata) refusal() (code, message, requestID string) {
	code, message = c.code(), c.message()
	requestID = firstNonEmpty(c.RequestID, c.TraceID)
	if e := c.Error; e != nil {
		// A wrapper can carry an HTTP status or a generic error name. Prefer
		// WorkBuddy's five-digit codes, including those inside error.code.
		code = ""
		for _, candidate := range []string{(apiEnvelope{Code: e.InternalCode}).code(), e.Data.code(), c.code(), e.code(), e.Type} {
			if candidate == "" || candidate == "0" {
				continue
			}
			if n, err := strconv.Atoi(candidate); err == nil && n >= 10000 && n <= 99999 {
				code = candidate
				break
			}
			if code == "" {
				code = candidate
			}
		}
		message = firstNonEmpty(message, e.message(), e.Data.message())
		requestID = firstNonEmpty(requestID, e.RequestID, e.TraceID, e.Data.RequestID, e.Data.TraceID)
	}
	return code, message, requestID
}

func (c chunkMetadata) hasError() bool {
	code, message, _ := c.refusal()
	return (code != "" && code != "0") || message != ""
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

// retryHint is how long a limit still runs, in whole seconds, or 0 when nothing
// says. A Retry-After WorkBuddy sends is machine-stated and wins; otherwise the
// instant its message names is read.
func retryHint(headers http.Header, message string, now time.Time) int {
	if headers != nil {
		if value := strings.TrimSpace(headers.Get("Retry-After")); value != "" {
			if seconds, err := strconv.Atoi(value); err == nil {
				if seconds > 0 {
					return seconds
				}
				return 0
			}
			if at, err := http.ParseTime(value); err == nil {
				wait := at.Sub(now)
				if wait <= 0 {
					return 0
				}
				if seconds := int(wait / time.Second); seconds > 0 {
					return seconds
				}
				return 1
			}
		}
	}
	return resetHint(message, now)
}

// resetHint is how long a limit's message says it lasts, in whole seconds, or 0
// when the message names no instant still ahead of now.
//
// The number is not cosmetic: CPA reads pluginabi.Error.RetryAfterSeconds as the
// cooldown it applies (for a 429, to this model), and without it CPA falls back
// to its own quota backoff, which starts at one second and climbs. A limit that
// names its reset would then be retried long before the account is ready, and
// the console could only show CPA's guess instead of WorkBuddy's own deadline.
func resetHint(message string, now time.Time) int {
	m := resetInstant.FindStringSubmatch(message)
	if m == nil {
		return 0
	}
	hours, err := strconv.Atoi(m[8])
	if err != nil {
		return 0
	}
	minutes := 0
	if m[9] != "" {
		if minutes, err = strconv.Atoi(m[9]); err != nil {
			return 0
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
		return 0
	}
	wait := at.Sub(now)
	if wait <= 0 || wait > maxResetHint {
		return 0
	}
	if seconds := int(wait / time.Second); seconds > 0 {
		return seconds
	}
	return 1
}

func (r upstreamResponse) classify(reply chunkMetadata) error {
	c, status := r.credential, r.status
	site, ok := siteFor(c.Site)
	if !ok {
		site = siteSpec{Name: "WorkBuddy"}
	}
	code, message, requestID := reply.refusal()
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
	// A business code can override a successful HTTP stream status.
	effective := status
	switch code {
	case "11153", "11158":
		effective = http.StatusForbidden
	case "14018":
		effective = http.StatusTooManyRequests
	case "10085":
		effective = http.StatusBadRequest
	}
	if effective == 0 {
		effective = http.StatusBadGateway
	}
	switch {
	case effective == http.StatusUnauthorized:
		return pluginabi.NewError("reauth_required", site.Name+" sign-in has expired; sign in again", http.StatusUnauthorized)
	case effective == http.StatusPaymentRequired:
		return pluginabi.NewError("payment_required", site.Name+": credits are spent: "+message, effective)
	case effective == http.StatusForbidden:
		return pluginabi.NewError("forbidden", site.Name+": "+message, effective)
	case effective == http.StatusTooManyRequests:
		// WorkBuddy's 14018 names an instant for this model and tells the user to
		// switch models, so the refusal stays model-scoped: marking the whole
		// credential would cool models the allowance still covers.
		err := pluginabi.NewError("rate_limited", site.Name+" is limiting this model: "+message, effective)
		err.RetryAfterSeconds = retryHint(r.headers, message, time.Now())
		return err
	case effective >= 500:
		return pluginabi.NewError("upstream_error", site.Name+" upstream failed: "+message, http.StatusBadGateway)
	case effective == http.StatusNotFound:
		return pluginabi.NewError("not_found", site.Name+": "+message, effective)
	case effective >= 300 && effective < 500:
		if strings.Contains(strings.ToLower(message), "prompt is too long") {
			message = "the prompt is longer than this model takes: " + message
		}
		return pluginabi.NewError("invalid_request", site.Name+": "+message, effective)
	default:
		return pluginabi.NewError("upstream_error", site.Name+": "+message, http.StatusBadGateway)
	}
}
