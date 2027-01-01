package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCooldownConfigParsing(t *testing.T) {
	resetPluginState()

	if cfg := getConfig(); cfg.CooldownHours != 24 || !reflect.DeepEqual(cfg.CooldownStatusCodes, []int{429}) {
		t.Fatalf("defaults = hours:%d codes:%v", cfg.CooldownHours, cfg.CooldownStatusCodes)
	}

	validCases := []struct {
		name      string
		yaml      string
		wantHours int
		wantCodes []int
	}{
		{
			name:      "empty uses defaults",
			yaml:      "",
			wantHours: 24,
			wantCodes: []int{429},
		},
		{
			name:      "int array and custom hours",
			yaml:      "cooldown_hours: 12\ncooldown_status_codes: [429, 503]\n",
			wantHours: 12,
			wantCodes: []int{429, 503},
		},
		{
			name:      "string array deduplicated",
			yaml:      "cooldown_status_codes:\n  - \"429\"\n  - \"502\"\n  - \"429\"\n  - \"503, 504\"\n",
			wantHours: 24,
			wantCodes: []int{429, 502, 503, 504},
		},
		{
			name:      "mixed int and string array",
			yaml:      "cooldown_status_codes: [429, \"503\"]\n",
			wantHours: 24,
			wantCodes: []int{429, 503},
		},
		{
			name:      "single int scalar",
			yaml:      "cooldown_status_codes: 503\n",
			wantHours: 24,
			wantCodes: []int{503},
		},
		{
			name:      "single string scalar with comma list",
			yaml:      "cooldown_status_codes: \"429, 503\"\n",
			wantHours: 24,
			wantCodes: []int{429, 503},
		},
		{
			name:      "blank scalar falls back to default 429",
			yaml:      "cooldown_status_codes: \"\"\n",
			wantHours: 24,
			wantCodes: []int{429},
		},
		{
			name:      "null falls back to default 429",
			yaml:      "cooldown_status_codes: null\n",
			wantHours: 24,
			wantCodes: []int{429},
		},
		{
			name:      "explicit empty sequence disables cooldown status codes",
			yaml:      "cooldown_status_codes: []\n",
			wantHours: 24,
			wantCodes: []int{},
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := configure([]byte(tc.yaml)); err != nil {
				t.Fatalf("configure(%q) failed: %v", tc.yaml, err)
			}
			cfg := getConfig()
			if cfg.CooldownHours != tc.wantHours || !reflect.DeepEqual(cfg.CooldownStatusCodes, tc.wantCodes) {
				t.Fatalf("got hours=%d codes=%v, want hours=%d codes=%v", cfg.CooldownHours, cfg.CooldownStatusCodes, tc.wantHours, tc.wantCodes)
			}
		})
	}

	invalidCases := []string{
		"cooldown_hours: 0",
		"cooldown_hours: -5",
		"cooldown_hours: 745",
		"cooldown_status_codes: abc",
		"cooldown_status_codes: 99",
		"cooldown_status_codes: 600",
		"cooldown_status_codes: [429, \"bad\"]",
		"cooldown_status_codes: [\"\"]",
		"cooldown_status_codes: {a: 429}",
	}
	for _, raw := range invalidCases {
		if err := configure([]byte(raw)); err == nil {
			t.Fatalf("configure(%q) unexpectedly succeeded", raw)
		}
	}
	_ = configure(nil)
}

func TestCooldownStateMachineAndQuotaResetBranches(t *testing.T) {
	resetPluginState()
	authDir := t.TempDir()
	useTestAuthDir(t, authDir)

	now := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }

	// 1. Healthy -> first hit without upstream deadline -> default 24h cooldown.
	rec := recordModelCooldown("acct-1.json", "WorkBuddy/GLM-5.3", siteWorkBuddy, 429, "14018", time.Time{}, false, now)
	if rec.CooldownSource != cooldownSourceDefault24h {
		t.Fatalf("source = %q, want %q", rec.CooldownSource, cooldownSourceDefault24h)
	}
	if !rec.CooldownUntil.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("cooldown_until = %s, want %s", rec.CooldownUntil, now.Add(24*time.Hour))
	}
	if !rec.AwaitingPostCooldownReset {
		t.Fatal("awaiting_post_cooldown_reset must be true when cooldown is triggered")
	}

	// 2. While already cooled, an earlier upstream deadline must NOT shorten cooldown_until.
	earlier := now.Add(2 * time.Hour)
	rec = recordModelCooldown("acct-1.json", "glm-5.3", siteWorkBuddy, 429, "14018", earlier, true, now.Add(time.Minute))
	if !rec.CooldownUntil.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("earlier deadline shortened cooldown: got %s, want %s", rec.CooldownUntil, now.Add(24*time.Hour))
	}

	// 3. While already cooled, a LATER upstream deadline MUST extend cooldown_until monotonically.
	later := now.Add(36 * time.Hour)
	rec = recordModelCooldown("acct-1.json", "glm-5.3", siteWorkBuddy, 429, "14018", later, true, now.Add(2*time.Minute))
	if !rec.CooldownUntil.Equal(later) || rec.CooldownSource != cooldownSourceUpstreamRetryAfter {
		t.Fatalf("later deadline did not extend monotonically: %+v", rec)
	}

	// 4. While already cooled, a repeated bare 429 without deadline must NOT shorten or overwrite active deadline.
	rec = recordModelCooldown("acct-1.json", "glm-5.3", siteWorkBuddy, 429, "", time.Time{}, false, now.Add(3*time.Minute))
	if !rec.CooldownUntil.Equal(later) || rec.CooldownSource != cooldownSourceUpstreamRetryAfter {
		t.Fatalf("bare 429 clobbered active deadline: %+v", rec)
	}

	// 5. Concurrent in-flight 2xx success while still actively cooled must NOT clear cooldown or awaiting flag.
	rec = recordModelSuccess("acct-1.json", "glm-5.3", siteWorkBuddy, now.Add(4*time.Minute))
	if !rec.CooldownUntil.Equal(later) || !rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.IsZero() {
		t.Fatalf("in-flight success during active cooldown mutated cooldown state: %+v", rec)
	}

	// 6. Branch A: first success after cooldown expires -> quota_reset_at = now + 24h, clear expired cooldown_until, awaiting=false.
	afterExpiry := later.Add(5 * time.Minute)
	now = afterExpiry
	rec = recordModelSuccess("acct-1.json", "glm-5.3", siteWorkBuddy, afterExpiry)
	wantReset := afterExpiry.Add(24 * time.Hour)
	if !rec.CooldownUntil.IsZero() || rec.CooldownSource != "" {
		t.Fatalf("expired cooldown was not cleared on Branch A success: %+v", rec)
	}
	if rec.AwaitingPostCooldownReset {
		t.Fatal("awaiting_post_cooldown_reset should be false after Branch A")
	}
	if !rec.QuotaResetAt.Equal(wantReset) || !rec.LastSuccessAt.Equal(afterExpiry) {
		t.Fatalf("Branch A quota_reset_at = %s (last_success=%s), want %s", rec.QuotaResetAt, rec.LastSuccessAt, wantReset)
	}

	// 7. Branch C: normal call inside reset window (now < quota_reset_at) keeps quota_reset_at unchanged.
	insideWindow := afterExpiry.Add(3 * time.Hour)
	now = insideWindow
	rec = recordModelSuccess("acct-1.json", "glm-5.3", siteWorkBuddy, insideWindow)
	if !rec.QuotaResetAt.Equal(wantReset) || !rec.LastSuccessAt.Equal(insideWindow) {
		t.Fatalf("Branch C altered quota_reset_at: got %s, want %s", rec.QuotaResetAt, wantReset)
	}

	// 8. Branch B: first success at or after quota_reset_at resets quota_reset_at = now + 24h.
	pastReset := wantReset.Add(10 * time.Minute)
	now = pastReset
	rec = recordModelSuccess("acct-1.json", "glm-5.3", siteWorkBuddy, pastReset)
	wantNextReset := pastReset.Add(24 * time.Hour)
	if !rec.QuotaResetAt.Equal(wantNextReset) || !rec.LastSuccessAt.Equal(pastReset) {
		t.Fatalf("Branch B quota_reset_at = %s, want %s", rec.QuotaResetAt, wantNextReset)
	}

	// 9. Single-model manual clear clears cooldown_until ONLY for target model, preserves awaiting_post_cooldown_reset=true,
	//    and next success enters Branch A!
	otherModelUntil := pastReset.Add(6 * time.Hour)
	recordModelCooldown("acct-1.json", "glm-5.3", siteWorkBuddy, 429, "14018", pastReset.Add(5*time.Hour), true, pastReset)
	recordModelCooldown("acct-1.json", "deepseek-v4.1-flash", siteWorkBuddy, 429, "14018", otherModelUntil, true, pastReset)

	clearedRec, cleared := clearModelCooldown("acct-1.json", "workbuddy/GLM-5.3", pastReset.Add(time.Minute))
	if !cleared {
		t.Fatal("expected clearModelCooldown to report cleared=true")
	}
	if !clearedRec.CooldownUntil.IsZero() || clearedRec.CooldownSource != "" {
		t.Fatalf("manual clear left cooldown active: %+v", clearedRec)
	}
	if !clearedRec.AwaitingPostCooldownReset {
		t.Fatal("manual clear MUST preserve awaiting_post_cooldown_reset=true")
	}
	if until, active := activeCooldownUntil("acct-1.json", "deepseek-v4.1-flash", pastReset.Add(time.Minute)); !active || !until.Equal(otherModelUntil) {
		t.Fatalf("sibling model cooldown was affected: active=%v until=%s", active, until)
	}

	postClearSuccess := pastReset.Add(2 * time.Minute)
	now = postClearSuccess
	rec = recordModelSuccess("acct-1.json", "glm-5.3", siteWorkBuddy, postClearSuccess)
	if rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.Equal(postClearSuccess.Add(24*time.Hour)) {
		t.Fatalf("post-manual-clear success did not enter Branch A: %+v", rec)
	}
}

func TestCooldownPersistenceFileSafetyAndRestartReload(t *testing.T) {
	resetPluginState()
	authDir := t.TempDir()
	useTestAuthDir(t, authDir)

	now := time.Date(2026, 4, 2, 8, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }

	// Coexist orthogonally with 12h plan denials.
	acct := testAccount(t)
	denyModel(acct, "gpt-plan-denied", "personal_free_user")
	recordModelCooldown("acct-persist.json", "glm-5.3", siteWorkBuddyAI, 429, "14018", now.Add(4*time.Hour), true, now)
	recordModelCooldown("acct-persist.json", "gpt-5.5", siteWorkBuddyAI, 429, "", time.Time{}, false, now)
	clearModelCooldown("acct-persist.json", "gpt-5.5", now.Add(time.Minute))

	entries, err := os.ReadDir(authDir)
	if err != nil {
		t.Fatal(err)
	}
	foundCooldownFile := false
	foundDenialFile := false
	for _, e := range entries {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			t.Fatalf("forbidden .json state file created in authDir: %s", e.Name())
		}
		if e.Name() == cooldownsFileName {
			foundCooldownFile = true
		}
		if e.Name() == denialsFileName {
			foundDenialFile = true
		}
	}
	if !foundCooldownFile || !foundDenialFile {
		t.Fatalf("expected both %s and %s in authDir, got entries=%v", cooldownsFileName, denialsFileName, entries)
	}

	path := filepath.Join(authDir, cooldownsFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("file permissions = %o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"at-test-token", "rt-test-token", "Bearer", "Cookie"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("state file leaked secret substring %q: %s", secret, raw)
		}
	}

	// Simulate full process restart: clear in-memory maps and reload from disk.
	resetCooldownState()
	cooldownNow = func() time.Time { return now.Add(2 * time.Minute) }

	until, active := activeCooldownUntil("acct-persist.json", "glm-5.3", now.Add(2*time.Minute))
	if !active || !until.Equal(now.Add(4*time.Hour)) {
		t.Fatalf("reloaded active cooldown = active:%v until:%s", active, until)
	}
	clearedRec, ok := cooldownRecordFor("acct-persist.json", "gpt-5.5")
	if !ok || !clearedRec.CooldownUntil.IsZero() || !clearedRec.AwaitingPostCooldownReset {
		t.Fatalf("reloaded cleared record did not retain awaiting_post_cooldown_reset: %+v", clearedRec)
	}
}

func TestExecutorCooldownAndSuccessTracking(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())

	now := time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }

	if err := configure([]byte("cooldown_hours: 12\ncooldown_status_codes: [429, 503]\n")); err != nil {
		t.Fatal(err)
	}

	modelConfig := jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3","gpt-5.5"]}],"models":[{"id":"glm-5.3"},{"id":"gpt-5.5"}]}}`)
	bodyFor := func(model string) []byte {
		b, _ := json.Marshal(map[string]any{"model": model, "messages": []map[string]any{{"role": "user", "content": "hi"}}})
		return b
	}

	// 1. 2xx embedded JSON 14018 refusal must trigger cooldown (NOT success!).
	resetAt := now.Add(3 * time.Hour)
	senderRefusal := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, modelsPath) {
			return modelConfig, nil
		}
		return jsonReply(200, `{"code":14018,"msg":"usage exceeds frequency limit, your usage will reset at `+resetAt.In(beijingZone).Format("2006-01-02 15:04:05")+` UTC+8"}`), nil
	}}
	_, err := execute(pluginapi.ExecutorRequest{
		AuthID:      "wb-exec-1.json",
		Model:       "workbuddy/glm-5.3",
		Payload:     bodyFor("glm-5.3"),
		StorageJSON: testCredential(siteWorkBuddy),
	}, senderRefusal)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.Code != pluginabi.ErrorCodeTransientRateLimit || perr.HTTPStatus != http.StatusTooManyRequests || perr.RetryAfterSeconds != 1 || perr.CredentialScoped {
		t.Fatalf("2xx 14018 refusal CPA error = %#v, want transient_rate_limit 429 1s non-credential-scoped", err)
	}
	rec, ok := cooldownRecordFor("wb-exec-1.json", "glm-5.3")
	if !ok || !rec.CooldownUntil.Equal(resetAt.UTC()) || rec.CooldownSource != cooldownSourceUpstreamRetryAfter || !rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.IsZero() || !rec.LastSuccessAt.IsZero() {
		t.Fatalf("2xx 14018 refusal produced unexpected state: %+v", rec)
	}

	// 2. Custom configured 503 without Retry-After triggers default cooldown_hours (12h) and returns transient 429 (1s) to CPA.
	sender503 := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, modelsPath) {
			return modelConfig, nil
		}
		return jsonReply(503, `{"error":{"type":"overloaded_error","message":"backend busy"}}`), nil
	}}
	_, err = execute(pluginapi.ExecutorRequest{
		AuthID:      "wb-exec-1.json",
		Model:       "gpt-5.5",
		Payload:     bodyFor("gpt-5.5"),
		StorageJSON: testCredential(siteWorkBuddy),
	}, sender503)
	perr = nil
	if !errors.As(err, &perr) || perr.Code != pluginabi.ErrorCodeTransientRateLimit || perr.HTTPStatus != http.StatusTooManyRequests || perr.RetryAfterSeconds != 1 || perr.CredentialScoped {
		t.Fatalf("503 cooldown CPA error = %#v", err)
	}
	rec503, ok := cooldownRecordFor("wb-exec-1.json", "gpt-5.5")
	if !ok || rec503.CooldownSource != cooldownSourceDefault24h || !rec503.CooldownUntil.Equal(now.Add(12*time.Hour)) || rec503.StatusCode != 503 || !rec503.AwaitingPostCooldownReset {
		t.Fatalf("503 cooldown record = %+v", rec503)
	}

	// 3. Manual clear + real 2xx non-streaming success triggers Branch A (quota_reset_at = now + 12h).
	clearModelCooldown("wb-exec-1.json", "glm-5.3", now.Add(time.Minute))
	now = now.Add(2 * time.Minute)
	senderOK := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, modelsPath) {
			return modelConfig, nil
		}
		return jsonReply(200, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\n"), nil
	}}
	if _, err := execute(pluginapi.ExecutorRequest{
		AuthID:      "wb-exec-1.json",
		Model:       "glm-5.3",
		Payload:     bodyFor("glm-5.3"),
		StorageJSON: testCredential(siteWorkBuddy),
	}, senderOK); err != nil {
		t.Fatalf("healthy execute failed: %v", err)
	}
	rec, _ = cooldownRecordFor("wb-exec-1.json", "glm-5.3")
	if rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.Equal(now.Add(12*time.Hour)) || !rec.LastSuccessAt.Equal(now) {
		t.Fatalf("Branch A after execute() failed: %+v", rec)
	}
}

func TestExecuteStreamCooldownAndSuccessTracking(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())

	now := time.Date(2026, 4, 4, 15, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }

	origOpen, origRead, origEmit, origFinished := openHTTPStream, readStreamChunk, emitStreamFrame, pumpFinished
	t.Cleanup(func() {
		openHTTPStream, readStreamChunk, emitStreamFrame, pumpFinished = origOpen, origRead, origEmit, origFinished
	})

	modelConfig := jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`)
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return modelConfig, nil
	}}
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})

	// 1. 2xx SSE refusal frame (14018 without reset time) -> triggers default_24h cooldown, NEVER records success.
	finished1 := make(chan struct{})
	pumpFinished = func(string) { close(finished1) }
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "s-refuse"}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		return hostReadResponse{Payload: []byte("data: {\"code\":14018,\"msg\":\"usage exceeds frequency limit\"}\n\n"), Done: true}, nil
	}
	emitStreamFrame = func(string, []byte, []usageMeasurement) error { return nil }

	_, err := executeStream(pluginapi.ExecutorRequest{
		AuthID: "wb-stream-1.json", Model: "glm-5.3", Stream: true,
		Payload: body, StorageJSON: testCredential(siteWorkBuddy),
	}, "cb", "out-1", sender)
	<-finished1
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.Code != pluginabi.ErrorCodeTransientRateLimit || perr.HTTPStatus != 429 || perr.RetryAfterSeconds != 1 {
		t.Fatalf("stream 14018 refusal err = %#v", err)
	}
	rec, ok := cooldownRecordFor("wb-stream-1.json", "glm-5.3")
	if !ok || rec.CooldownSource != cooldownSourceDefault24h || !rec.CooldownUntil.Equal(now.Add(24*time.Hour)) || !rec.AwaitingPostCooldownReset || !rec.LastSuccessAt.IsZero() {
		t.Fatalf("stream 14018 refusal state = %+v", rec)
	}

	// 2. Manual clear + real 2xx SSE content stream -> records Branch A quota_reset_at = now + 24h!
	clearModelCooldown("wb-stream-1.json", "glm-5.3", now.Add(time.Minute))
	now = now.Add(2 * time.Minute)
	finished2 := make(chan struct{})
	pumpFinished = func(string) { close(finished2) }
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "s-ok"}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		return hostReadResponse{Payload: []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"), Done: true}, nil
	}
	if _, err := executeStream(pluginapi.ExecutorRequest{
		AuthID: "wb-stream-1.json", Model: "glm-5.3", Stream: true,
		Payload: body, StorageJSON: testCredential(siteWorkBuddy),
	}, "cb", "out-2", sender); err != nil {
		t.Fatalf("healthy stream failed: %v", err)
	}
	<-finished2

	rec, _ = cooldownRecordFor("wb-stream-1.json", "glm-5.3")
	if rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.Equal(now.Add(24*time.Hour)) || !rec.LastSuccessAt.Equal(now) {
		t.Fatalf("Branch A after executeStream() failed: %+v", rec)
	}
}

func TestSchedulerPickCooldownBypassAndAllCooledReject(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())

	now := time.Date(2026, 4, 5, 9, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }

	// acct-a cooled for glm-5.3 (30m left); acct-b healthy; acct-a healthy for deepseek-v4.1-flash.
	recordModelCooldown("acct-a.json", "glm-5.3", siteWorkBuddy, 429, "14018", now.Add(30*time.Minute), true, now)

	callPick := func(req pluginapi.SchedulerPickRequest) schedulerPickResponse {
		t.Helper()
		out, err := handleMethod("scheduler.pick", mustJSON(t, req))
		if err != nil {
			t.Fatalf("scheduler.pick error: %v", err)
		}
		return out.(schedulerPickResponse)
	}

	// 1. Model normalization parity: WorkBuddy/GLM-5.3 excludes acct-a, keeps acct-b (Handled=false so CPA picks acct-b).
	resp := callPick(pluginapi.SchedulerPickRequest{
		Model: "WorkBuddy/GLM-5.3",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "acct-a.json", Provider: "workbuddy"},
			{ID: "acct-b.json", Provider: "workbuddy"},
		},
	})
	if resp.Handled || resp.Reject || !reflect.DeepEqual(resp.ExcludeCandidates, []string{"acct-a.json"}) {
		t.Fatalf("partial cooldown pick = %+v", resp)
	}

	// 2. Other model on acct-a is NOT affected.
	resp = callPick(pluginapi.SchedulerPickRequest{
		Model: "deepseek-v4.1-flash",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "acct-a.json", Provider: "workbuddy"},
		},
	})
	if resp.Handled || resp.Reject || len(resp.ExcludeCandidates) != 0 {
		t.Fatalf("sibling model pick = %+v, want untouched", resp)
	}

	// 3. Cool acct-b too (10m left, shorter than acct-a's 30m).
	recordModelCooldown("acct-b.json", "glm-5.3", siteWorkBuddyAI, 429, "", now.Add(10*time.Minute), true, now)

	// 3a. Mixed providers: all WorkBuddy cooled, but claude candidate exists -> exclude WB, Handled=false (do NOT reject!).
	resp = callPick(pluginapi.SchedulerPickRequest{
		Model: "glm-5.3",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "acct-a.json", Provider: "workbuddy"},
			{ID: "acct-b.json", Provider: "workbuddy"},
			{ID: "claude-1.json", Provider: "claude"},
		},
	})
	if resp.Handled || resp.Reject || !reflect.DeepEqual(resp.ExcludeCandidates, []string{"acct-a.json", "acct-b.json"}) {
		t.Fatalf("mixed provider pick = %+v", resp)
	}

	// 3b. Only WorkBuddy candidates and ALL cooled -> Reject=true, HTTP 429, RetryAfter = shortest remaining (600s).
	resp = callPick(pluginapi.SchedulerPickRequest{
		Model: "glm-5.3",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "acct-a.json", Provider: "workbuddy"},
			{ID: "acct-b.json", Provider: "workbuddy"},
		},
	})
	if !resp.Handled || !resp.Reject || resp.RejectHTTPStatus != http.StatusTooManyRequests || resp.RejectRetryAfterSeconds != 600 || !strings.Contains(resp.RejectReason, "glm-5.3") {
		t.Fatalf("all-cooled reject = %+v, want Reject=true HTTP 429 RetryAfter=600", resp)
	}

	// 3c. Sub-second remaining cooldown still clamps RejectRetryAfterSeconds to at least 1.
	now = now.Add(10*time.Minute - 200*time.Millisecond)
	resp = callPick(pluginapi.SchedulerPickRequest{
		Model: "glm-5.3",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "acct-a.json", Provider: "workbuddy"},
			{ID: "acct-b.json", Provider: "workbuddy"},
		},
	})
	if !resp.Handled || !resp.Reject || resp.RejectRetryAfterSeconds != 1 {
		t.Fatalf("sub-second reject = %+v, want RetryAfter=1", resp)
	}

	// 4. Manual clear of acct-a immediately removes it from exclusion list.
	now = time.Date(2026, 4, 5, 9, 1, 0, 0, time.UTC)
	clearModelCooldown("acct-a.json", "glm-5.3", now)
	resp = callPick(pluginapi.SchedulerPickRequest{
		Model: "glm-5.3",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "acct-a.json", Provider: "workbuddy"},
			{ID: "acct-b.json", Provider: "workbuddy"},
		},
	})
	if resp.Handled || resp.Reject || !reflect.DeepEqual(resp.ExcludeCandidates, []string{"acct-b.json"}) {
		t.Fatalf("post-clear pick = %+v, want only acct-b excluded", resp)
	}
}

func TestManagementCooldownsAPIAndWebUI(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())

	now := time.Date(2026, 4, 6, 14, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }

	// 1. management.register publishes routes and /cooldowns resource menu.
	regOut, err := handleMethod("management.register", mustJSON(t, map[string]any{
		"resource_base_path": "/v8/resource/plugins/omc-workbuddy-oauth",
	}))
	if err != nil {
		t.Fatal(err)
	}
	regMap := regOut.(map[string]any)
	routes := regMap["routes"].([]map[string]any)
	if len(routes) != 2 || routes[0]["path"] != "/workbuddy/cooldowns" || routes[1]["path"] != "/workbuddy/cooldowns/clear" {
		t.Fatalf("routes = %+v", routes)
	}
	resources := regMap["resources"].([]map[string]any)
	foundMenu := false
	for _, r := range resources {
		if r["path"] == "/cooldowns" && r["menu"] == "WorkBuddy Cooldowns" {
			foundMenu = true
		}
	}
	if !foundMenu {
		t.Fatalf("missing /cooldowns resource menu in %+v", resources)
	}

	// 2. Unauthenticated /cooldowns HTML resource: self-contained, no CDN, no secrets, GET-only.
	for _, path := range []string{
		resourcePrefix + "/cooldowns",
		"/v8/resource/plugins/omc-workbuddy-oauth/cooldowns",
		"/cooldowns",
	} {
		rawResp, err := handleMethod("management.handle", mustJSON(t, map[string]any{
			"Method": http.MethodGet,
			"Path":   path,
		}))
		if err != nil {
			t.Fatalf("GET %s error: %v", path, err)
		}
		resp := rawResp.(pluginapi.ManagementResponse)
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Headers.Get("Content-Type"), "text/html") {
			t.Fatalf("GET %s = status:%d headers:%v", path, resp.StatusCode, resp.Headers)
		}
		html := string(resp.Body)
		if regexp.MustCompile(`(?i)<(?:script|link)[^>]+(?:src|href)\s*=\s*["']https?://`).MatchString(html) {
			t.Fatalf("HTML at %s must not load external CDN assets", path)
		}
		for _, want := range []string{
			"cli-proxy-auth",
			"managementKey",
			"serverOffsetMs",
			"6000",
			"1000",
			"/workbuddy/cooldowns",
			"/workbuddy/cooldowns/clear",
			"cooldown_reason",
			"rate_limit_cooldown_minutes",
			"config/plugins/configs",
			"omc-workbuddy-oauth",
			"短期限流",
			"额度耗尽",
		} {
			if !strings.Contains(html, want) {
				t.Fatalf("HTML missing expected token %q", want)
			}
		}
		for _, forbidden := range []string{"at-test-token", "rt-test-token", "sk-"} {
			if strings.Contains(html, forbidden) {
				t.Fatalf("HTML leaked forbidden string %q", forbidden)
			}
		}
	}
	nonGetResp, _ := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodPost,
		"Path":   resourcePrefix + "/cooldowns",
	}))
	if got := nonGetResp.(pluginapi.ManagementResponse); got.StatusCode != http.StatusMethodNotAllowed || got.Headers.Get("Allow") != http.MethodGet {
		t.Fatalf("POST /cooldowns = %+v, want 405", got)
	}

	// 3. Seed state + mock host.auth.list with WorkBuddy & non-WorkBuddy entries.
	recordModelCooldown("wb-cn-1.json", "deepseek-v4.1-flash", siteWorkBuddy, 429, "14018", now.Add(2*time.Hour), true, now)
	recordModelCooldown("wb-ai-2.json", "glm-5.3", siteWorkBuddyAI, 429, "", time.Time{}, false, now)

	listHostAuthFiles = func(callbackID string) ([]pluginapi.HostAuthFileEntry, error) {
		return []pluginapi.HostAuthFileEntry{
			{ID: "wb-cn-1.json", Name: "wb-cn-1.json", Provider: "workbuddy", Label: "Ada CN", Status: "active", Path: "/secret/path/wb-cn-1.json"},
			{ID: "wb-ai-2.json", Name: "wb-ai-2.json", Provider: "workbuddy", AccountType: "workbuddy-ai", Label: "Bob AI", Status: "active"},
			{ID: "claude-1.json", Name: "claude-1.json", Provider: "claude", Label: "Foreign Account"},
		}, nil
	}

	for _, apiPath := range []string{
		"/workbuddy/cooldowns",
		"/v0/management/workbuddy/cooldowns",
		"/v8/management/workbuddy/cooldowns",
		"/v8/management/plugin-routes/omc-workbuddy-oauth/workbuddy/cooldowns",
	} {
		out, err := handleMethod("management.handle", mustJSON(t, map[string]any{
			"Method":           http.MethodGet,
			"Path":             apiPath,
			"host_callback_id": "cb-1",
		}))
		if err != nil {
			t.Fatalf("GET %s error: %v", apiPath, err)
		}
		resp := out.(pluginapi.ManagementResponse)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", apiPath, resp.StatusCode, resp.Body)
		}
		if strings.Contains(string(resp.Body), "/secret/path") || strings.Contains(string(resp.Body), "Foreign Account") {
			t.Fatalf("GET %s leaked foreign or host path metadata: %s", apiPath, resp.Body)
		}
		var payload cooldownListResponse
		if err := json.Unmarshal(resp.Body, &payload); err != nil {
			t.Fatalf("decode GET %s: %v", apiPath, err)
		}
		if payload.ServerTime != now.Format(time.RFC3339) {
			t.Fatalf("server_time = %q, want %q", payload.ServerTime, now.Format(time.RFC3339))
		}
		if payload.Config.CooldownHours != 24 || !reflect.DeepEqual(payload.Config.CooldownStatusCodes, []int{429}) {
			t.Fatalf("config = %+v", payload.Config)
		}
		if payload.Summary.ActiveCooldowns != 2 || payload.Summary.KnownAccounts != 2 || len(payload.Items) != 2 {
			t.Fatalf("summary/items = %+v / %+v", payload.Summary, payload.Items)
		}
		// Earliest unfreeze (2h) sorts before 24h.
		if payload.Items[0].AuthID != "wb-cn-1.json" || payload.Items[0].AccountLabel != "Ada CN" || payload.Items[0].CooldownSource != cooldownSourceUpstreamRetryAfter || payload.Items[0].CooldownRemainingSeconds != 7200 {
			t.Fatalf("items[0] = %+v", payload.Items[0])
		}
		if payload.Items[1].AuthID != "wb-ai-2.json" || payload.Items[1].AccountLabel != "Bob AI" || payload.Items[1].Site != siteWorkBuddyAI || payload.Items[1].CooldownSource != cooldownSourceDefault24h {
			t.Fatalf("items[1] = %+v", payload.Items[1])
		}
	}

	// 4. Graceful degradation if host.auth.list fails.
	listHostAuthFiles = func(string) ([]pluginapi.HostAuthFileEntry, error) {
		return nil, errors.New("host callback unavailable")
	}
	degradedOut, _ := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodGet,
		"Path":   "/v0/management/workbuddy/cooldowns",
	}))
	if degradedResp := degradedOut.(pluginapi.ManagementResponse); degradedResp.StatusCode != http.StatusOK {
		t.Fatalf("degraded GET status = %d", degradedResp.StatusCode)
	}

	// 5. POST /workbuddy/cooldowns/clear (with v8 prefix) clears target model and preserves awaiting_post_cooldown_reset=true.
	clearOut, err := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodPost,
		"Path":   "/v8/management/workbuddy/cooldowns/clear",
		"Body":   []byte(`{"auth_id":"wb-cn-1.json","model":"WorkBuddy/DeepSeek-V4.1-Flash"}`),
	}))
	if err != nil {
		t.Fatal(err)
	}
	clearResp := clearOut.(pluginapi.ManagementResponse)
	if clearResp.StatusCode != http.StatusOK {
		t.Fatalf("clear status = %d body=%s", clearResp.StatusCode, clearResp.Body)
	}
	var clearBody struct {
		OK                        bool   `json:"ok"`
		Cleared                   bool   `json:"cleared"`
		AuthID                    string `json:"auth_id"`
		Model                     string `json:"model"`
		AwaitingPostCooldownReset bool   `json:"awaiting_post_cooldown_reset"`
	}
	if err := json.Unmarshal(clearResp.Body, &clearBody); err != nil {
		t.Fatal(err)
	}
	if !clearBody.OK || !clearBody.Cleared || clearBody.Model != "deepseek-v4.1-flash" || !clearBody.AwaitingPostCooldownReset {
		t.Fatalf("clearBody = %+v", clearBody)
	}
	if _, active := activeCooldownUntil("wb-cn-1.json", "deepseek-v4.1-flash", now); active {
		t.Fatal("cleared model is still active in cooldown store")
	}

	// 6. Validation & method errors on clear API.
	badOut, _ := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodPost,
		"Path":   "/v0/management/workbuddy/cooldowns/clear",
		"Body":   []byte(`{"auth_id":"wb-cn-1.json"}`),
	}))
	if badResp := badOut.(pluginapi.ManagementResponse); badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing model status = %d, want 400", badResp.StatusCode)
	}
	wrongMethodOut, _ := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodGet,
		"Path":   "/v0/management/workbuddy/cooldowns/clear",
	}))
	if got := wrongMethodOut.(pluginapi.ManagementResponse); got.StatusCode != http.StatusMethodNotAllowed || got.Headers.Get("Allow") != http.MethodPost {
		t.Fatalf("GET clear status = %+v, want 405 Allow: POST", got)
	}
}

func TestRateLimitCooldownMinutesConfigParsing(t *testing.T) {
	resetPluginState()

	if cfg := getConfig(); cfg.RateLimitCooldownMinutes != 5 || configuredRateLimitCooldownMinutes() != 5 || rateLimitCooldownDuration() != 5*time.Minute {
		t.Fatalf("default rate_limit_cooldown_minutes = %d (%s), want 5 (5m)", cfg.RateLimitCooldownMinutes, rateLimitCooldownDuration())
	}

	validCases := []struct {
		yaml string
		want int
	}{
		{"", 5},
		{"rate_limit_cooldown_minutes: 1\n", 1},
		{"rate_limit_cooldown_minutes: 15\n", 15},
		{"rate_limit_cooldown_minutes: 60\n", 60},
		{"cooldown_hours: 12\nrate_limit_cooldown_minutes: 10\ncooldown_status_codes: [429]\n", 10},
	}
	for _, tc := range validCases {
		if err := configure([]byte(tc.yaml)); err != nil {
			t.Fatalf("configure(%q) failed: %v", tc.yaml, err)
		}
		if got := getConfig().RateLimitCooldownMinutes; got != tc.want {
			t.Fatalf("configure(%q) rate_limit_cooldown_minutes = %d, want %d", tc.yaml, got, tc.want)
		}
		if got := rateLimitCooldownDuration(); got != time.Duration(tc.want)*time.Minute {
			t.Fatalf("configure(%q) rateLimitCooldownDuration() = %s, want %dm", tc.yaml, got, tc.want)
		}
	}

	for _, raw := range []string{
		"rate_limit_cooldown_minutes: 0",
		"rate_limit_cooldown_minutes: -5",
		"rate_limit_cooldown_minutes: 61",
	} {
		if err := configure([]byte(raw)); err == nil {
			t.Fatalf("configure(%q) unexpectedly accepted", raw)
		}
	}
	_ = configure(nil)
}

func TestDualCooldownReasonStateMachineInvariants(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }
	if err := configure([]byte("rate_limit_cooldown_minutes: 5\ncooldown_hours: 24\n")); err != nil {
		t.Fatal(err)
	}

	// 1. A fresh short rate limit: 5m window, source=short_rate_limit, reason=rate_limit,
	//    never arms awaiting_post_cooldown_reset and never touches quota_reset_at.
	rec := recordModelCooldownEvent(cooldownEvent{
		AuthID: "acct-rl.json", Model: "glm-5.3", Site: siteWorkBuddy,
		StatusCode: 429, Reason: cooldownReasonRateLimit, Now: now,
	})
	if rec.CooldownReason != cooldownReasonRateLimit || rec.CooldownSource != cooldownSourceShortRateLimit {
		t.Fatalf("fresh rate_limit record = %+v", rec)
	}
	if !rec.CooldownUntil.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("rate_limit cooldown_until = %s, want %s", rec.CooldownUntil, now.Add(5*time.Minute))
	}
	if rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.IsZero() {
		t.Fatalf("rate_limit must not arm awaiting or touch quota_reset_at: %+v", rec)
	}

	// 2. An active rate_limit is never shortened by an earlier candidate deadline.
	rec = recordModelCooldownEvent(cooldownEvent{
		AuthID: "acct-rl.json", Model: "glm-5.3", Site: siteWorkBuddy,
		StatusCode: 429, Reason: cooldownReasonRateLimit,
		UpstreamUntil: now.Add(2 * time.Minute), HasUpstreamDeadline: true, Now: now.Add(30 * time.Second),
	})
	if !rec.CooldownUntil.Equal(now.Add(5*time.Minute)) || rec.CooldownSource != cooldownSourceShortRateLimit {
		t.Fatalf("earlier candidate shortened active rate_limit: %+v", rec)
	}

	// 3. An active rate_limit followed by quota_exhausted upgrades reason, extends until and arms awaiting.
	quotaUntil := now.Add(24 * time.Hour)
	rec = recordModelCooldownEvent(cooldownEvent{
		AuthID: "acct-rl.json", Model: "glm-5.3", Site: siteWorkBuddy,
		StatusCode: 429, BusinessCode: "14018", Reason: cooldownReasonQuotaExhausted,
		UpstreamUntil: quotaUntil, HasUpstreamDeadline: true, Now: now.Add(time.Minute),
	})
	if rec.CooldownReason != cooldownReasonQuotaExhausted || !rec.CooldownUntil.Equal(quotaUntil) || rec.CooldownSource != cooldownSourceUpstreamRetryAfter {
		t.Fatalf("rate_limit -> quota_exhausted upgrade failed: %+v", rec)
	}
	if !rec.AwaitingPostCooldownReset || !rec.QuotaResetAt.IsZero() {
		t.Fatalf("quota_exhausted upgrade state = %+v", rec)
	}

	// 4. An active 24h quota_exhausted is never shortened or downgraded by a later rate_limit.
	rec = recordModelCooldownEvent(cooldownEvent{
		AuthID: "acct-rl.json", Model: "glm-5.3", Site: siteWorkBuddy,
		StatusCode: 429, Reason: cooldownReasonRateLimit, Now: now.Add(2 * time.Minute),
	})
	if rec.CooldownReason != cooldownReasonQuotaExhausted || !rec.CooldownUntil.Equal(quotaUntil) || rec.CooldownSource != cooldownSourceUpstreamRetryAfter {
		t.Fatalf("rate_limit downgraded or shortened the 24h quota cooldown: %+v", rec)
	}
	if !rec.AwaitingPostCooldownReset {
		t.Fatalf("awaiting flag lost while quota cooldown active: %+v", rec)
	}

	// 5. rate_limit never modifies an existing quota_reset_at window (Branch A).
	recordModelCooldown("acct-rl.json", "gpt-5.5", siteWorkBuddy, 429, "14018", now.Add(time.Hour), true, now)
	afterExpiry := now.Add(2 * time.Hour)
	now = afterExpiry
	branchA := recordModelSuccess("acct-rl.json", "gpt-5.5", siteWorkBuddy, afterExpiry)
	if branchA.QuotaResetAt.IsZero() || branchA.AwaitingPostCooldownReset {
		t.Fatalf("Branch A state = %+v", branchA)
	}
	now = afterExpiry.Add(time.Hour)
	rec = recordModelCooldownEvent(cooldownEvent{
		AuthID: "acct-rl.json", Model: "gpt-5.5", Site: siteWorkBuddy,
		StatusCode: 429, Reason: cooldownReasonRateLimit, Now: now,
	})
	if !rec.QuotaResetAt.Equal(branchA.QuotaResetAt) || rec.AwaitingPostCooldownReset {
		t.Fatalf("rate_limit modified quota_reset_at or armed awaiting: %+v", rec)
	}

	// 6. Clearing a rate_limit cooldown must NOT arm awaiting_post_cooldown_reset.
	clearedRec, cleared := clearModelCooldown("acct-rl.json", "gpt-5.5", now.Add(time.Minute))
	if !cleared || !clearedRec.CooldownUntil.IsZero() || clearedRec.CooldownSource != "" {
		t.Fatalf("clear rate_limit = %+v cleared=%v", clearedRec, cleared)
	}
	if clearedRec.AwaitingPostCooldownReset {
		t.Fatalf("clearing rate_limit armed awaiting_post_cooldown_reset: %+v", clearedRec)
	}

	// 7. Clearing a quota_exhausted cooldown preserves awaiting_post_cooldown_reset = true.
	recordModelCooldown("acct-rl.json", "deepseek-v4.1-flash", siteWorkBuddy, 429, "14018", time.Time{}, false, now)
	clearedRec, cleared = clearModelCooldown("acct-rl.json", "deepseek-v4.1-flash", now.Add(time.Minute))
	if !cleared || !clearedRec.AwaitingPostCooldownReset {
		t.Fatalf("clear quota_exhausted = %+v cleared=%v, want awaiting=true", clearedRec, cleared)
	}
}

func TestLegacyCooldownStateFileDefaultsReasonToQuotaExhausted(t *testing.T) {
	resetPluginState()
	authDir := t.TempDir()
	useTestAuthDir(t, authDir)
	now := time.Date(2026, 5, 2, 8, 0, 0, 0, time.UTC)

	legacy := map[string]any{
		"version": 1,
		"accounts": map[string]any{
			"legacy-1.json": map[string]any{
				"glm-5.3": map[string]any{
					"cooldown_until":               now.Add(2 * time.Hour).Format(time.RFC3339),
					"cooldown_source":              cooldownSourceDefault24h,
					"awaiting_post_cooldown_reset": true,
					"updated_at":                   now.Format(time.RFC3339),
				},
			},
		},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authDir, cooldownsFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	resetCooldownState()
	cooldownNow = func() time.Time { return now }

	rec, ok := cooldownRecordFor("legacy-1.json", "glm-5.3")
	if !ok {
		t.Fatal("legacy record was not loaded")
	}
	if rec.CooldownReason != cooldownReasonQuotaExhausted {
		t.Fatalf("legacy empty cooldown_reason = %q, want %q", rec.CooldownReason, cooldownReasonQuotaExhausted)
	}
	if !rec.AwaitingPostCooldownReset || !rec.CooldownUntil.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("legacy record = %+v", rec)
	}

	out := handleGetCooldowns("")
	if out.StatusCode != http.StatusOK {
		t.Fatalf("GET cooldowns status = %d", out.StatusCode)
	}
	var payload cooldownListResponse
	if err := json.Unmarshal(out.Body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Items) != 1 || payload.Items[0].CooldownReason != cooldownReasonQuotaExhausted {
		t.Fatalf("items = %+v, want one quota_exhausted item", payload.Items)
	}
	if payload.Config.RateLimitCooldownMinutes != 5 {
		t.Fatalf("config.rate_limit_cooldown_minutes = %d, want 5", payload.Config.RateLimitCooldownMinutes)
	}
}

func TestManagementCooldownsRateLimitFieldsAndNoNewRoutes(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())
	now := time.Date(2026, 5, 3, 9, 0, 0, 0, time.UTC)
	cooldownNow = func() time.Time { return now }
	if err := configure([]byte("rate_limit_cooldown_minutes: 7\n")); err != nil {
		t.Fatal(err)
	}

	// management.register must keep exactly the two existing plugin management routes.
	regOut, err := handleMethod("management.register", nil)
	if err != nil {
		t.Fatal(err)
	}
	routes := regOut.(map[string]any)["routes"].([]map[string]any)
	if len(routes) != 2 {
		t.Fatalf("routes = %+v, want exactly 2 existing routes", routes)
	}
	if routes[0]["path"] != cooldownsAPIPath || routes[1]["path"] != cooldownsClearAPIPath {
		t.Fatalf("routes = %+v", routes)
	}

	recordModelCooldownEvent(cooldownEvent{
		AuthID: "wb-rl.json", Model: "glm-5.3", Site: siteWorkBuddy,
		StatusCode: 429, Reason: cooldownReasonRateLimit, Now: now,
	})
	recordModelCooldown("wb-q.json", "glm-5.3", siteWorkBuddy, 429, "14018", now.Add(3*time.Hour), true, now)

	out, err := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodGet,
		"Path":   "/v0/management/workbuddy/cooldowns",
	}))
	if err != nil {
		t.Fatal(err)
	}
	resp := out.(pluginapi.ManagementResponse)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET cooldowns status = %d body=%s", resp.StatusCode, resp.Body)
	}
	var payload cooldownListResponse
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Config.RateLimitCooldownMinutes != 7 || payload.Config.CooldownHours != 24 {
		t.Fatalf("config = %+v", payload.Config)
	}
	if len(payload.Items) != 2 {
		t.Fatalf("items = %+v, want 2", payload.Items)
	}
	// The 7m short rate limit sorts before the 3h quota cooldown.
	if payload.Items[0].AuthID != "wb-rl.json" || payload.Items[0].CooldownReason != cooldownReasonRateLimit || payload.Items[0].CooldownSource != cooldownSourceShortRateLimit || payload.Items[0].CooldownRemainingSeconds != 420 || payload.Items[0].AwaitingPostCooldownReset {
		t.Fatalf("items[0] = %+v", payload.Items[0])
	}
	if payload.Items[1].AuthID != "wb-q.json" || payload.Items[1].CooldownReason != cooldownReasonQuotaExhausted || !payload.Items[1].AwaitingPostCooldownReset {
		t.Fatalf("items[1] = %+v", payload.Items[1])
	}

	// Clearing the rate_limit record must keep awaiting_post_cooldown_reset = false.
	clearOut, err := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodPost,
		"Path":   "/v0/management/workbuddy/cooldowns/clear",
		"Body":   []byte(`{"auth_id":"wb-rl.json","model":"glm-5.3"}`),
	}))
	if err != nil {
		t.Fatal(err)
	}
	clearResp := clearOut.(pluginapi.ManagementResponse)
	if clearResp.StatusCode != http.StatusOK {
		t.Fatalf("clear status = %d body=%s", clearResp.StatusCode, clearResp.Body)
	}
	var clearBody struct {
		Cleared                   bool   `json:"cleared"`
		CooldownReason            string `json:"cooldown_reason"`
		AwaitingPostCooldownReset bool   `json:"awaiting_post_cooldown_reset"`
	}
	if err := json.Unmarshal(clearResp.Body, &clearBody); err != nil {
		t.Fatal(err)
	}
	if !clearBody.Cleared || clearBody.CooldownReason != cooldownReasonRateLimit || clearBody.AwaitingPostCooldownReset {
		t.Fatalf("clear body = %+v", clearBody)
	}

	// WebUI page carries the policy config control wired through the CPA v8
	// plugin config API with a GET-then-merge-then-PUT sequence, ETag/If-Match
	// concurrency guard, v0 plugin cooldown routes, and reason-aware modal copy.
	pageOut, err := handleMethod("management.handle", mustJSON(t, map[string]any{
		"Method": http.MethodGet,
		"Path":   resourcePrefix + "/cooldowns",
	}))
	if err != nil {
		t.Fatal(err)
	}
	html := string(pageOut.(pluginapi.ManagementResponse).Body)
	for _, want := range []string{
		"rateLimitMinutesInput",
		"saveRateLimitBtn",
		"rateLimitSaveStatus",
		"unwrapPluginConfig",
		"'/config/plugins/configs/' + encodeURIComponent(PLUGIN_CONFIG_ID)",
		"omc-workbuddy-oauth",
		"rate_limit_cooldown_minutes",
		"Object.assign",
		"仅对后续新触发的短期限流生效",
		"data-filter=\"rate_limit\"",
		"data-filter=\"quota\"",
		"短期限流不影响额度窗口",
		"const V0_MANAGEMENT_BASE = '/v0/management'",
		"const V8_MANAGEMENT_BASE = '/v8/management'",
		"apiRequestRaw(configPath, 'GET', undefined, V8_MANAGEMENT_BASE)",
		"apiRequestRaw(configPath, 'PUT', merged, V8_MANAGEMENT_BASE, putHeaders)",
		"readETag(currentResp.headers)",
		"'If-Match': etag",
		"resp.status === 412",
		"apiRequest('/workbuddy/cooldowns', 'GET', undefined, V0_MANAGEMENT_BASE)",
		"apiRequest('/workbuddy/cooldowns/clear', 'POST'",
		"V0_MANAGEMENT_BASE);",
		"data-reason=\"' + escapeHtml(reason)",
		"el.modalDescription.textContent",
		"MODAL_DESC_RATE_LIMIT",
		"MODAL_DESC_QUOTA",
		"本次仅解除当前短期限流",
		"不会置位“待冷却后首次成功”标记",
		"也不影响 24h 额度重置倒计时",
		"同时会保留“待冷却后首次成功”标记",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("cooldowns.html missing expected token %q", want)
		}
	}
	// Guard against the /v0/management prefix regression on the v8 config path.
	if strings.Contains(html, "'/v0/management' + subpath") ||
		strings.Contains(html, "apiRequest(configPath") ||
		regexp.MustCompile(`apiRequestRaw\([^\n]*configPath[^\n]*V0_MANAGEMENT_BASE`).MatchString(html) {
		t.Fatal("cooldowns.html routes plugin config requests through /v0/management")
	}
}
