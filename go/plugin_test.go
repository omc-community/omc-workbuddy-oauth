package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type fakeSender struct {
	mu    sync.Mutex
	calls []pluginapi.HTTPRequest
	reply func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error)
}

func (f *fakeSender) Do(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	return f.reply(req)
}

func (f *fakeSender) last() pluginapi.HTTPRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func jsonReply(status int, body string) pluginapi.HTTPResponse {
	return pluginapi.HTTPResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(body)}
}

func testCredential(site string) []byte {
	raw, _ := json.Marshal(credential{
		Site:    site,
		Access:  "at-test-token",
		Refresh: "rt-old",
		Expires: time.Now().Add(2 * time.Hour).UnixMilli(),
		UID:     "user-1",
		Name:    "Ada",
	})
	return raw
}

func useTestAuthDir(t *testing.T, dir string) {
	t.Helper()
	old := knownAuthDir()
	setAuthDir(dir)
	t.Cleanup(func() {
		authDirState.Lock()
		authDirState.dir = old
		authDirState.Unlock()
	})
}

// resetPluginState clears the caches one test's fixture would otherwise leak into
// the next.
func resetPluginState() {
	listingCache.Lock()
	listingCache.entries = nil
	listingCache.Unlock()
	gateMu.Lock()
	gates = map[string]*credentialGate{}
	gateMu.Unlock()
	flowMu.Lock()
	pendingFlows = map[string]pendingFlow{}
	flowMu.Unlock()
	denialMu.Lock()
	denials = map[string]map[string]modelDenial{}
	denialsLoaded = false
	denialMu.Unlock()
	resetConversationKeyCache()
	resetPromptRescueCache()
	resetCooldownState()
	resetManagementState()
	_ = configure(nil)
}

func TestStartLoginOpensTheBuildsSignInPage(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if !strings.HasSuffix(req.URL, "/v2/plugin/auth/state?platform=workbuddy") {
			t.Fatalf("start URL = %s", req.URL)
		}
		return jsonReply(200, `{"code":0,"data":{"state":"vendor-state","authUrl":"https://copilot.tencent.com/login/index?from=desktop"}}`), nil
	}}
	start, err := startLogin(pluginapi.AuthLoginStartRequest{
		Provider: siteWorkBuddy,
		Host:     pluginapi.HostConfigSummary{AuthDir: dir},
	}, sender)
	if err != nil {
		t.Fatal(err)
	}
	page, err := url.Parse(start.URL)
	if err != nil {
		t.Fatal(err)
	}
	if page.Host != "copilot.tencent.com" || page.Query().Get("version") != defaultAppVersion {
		t.Fatalf("page = %s", start.URL)
	}
	if len(page.Query().Get("loginSessionId")) != 32 {
		t.Fatalf("loginSessionId = %q", page.Query().Get("loginSessionId"))
	}
	if start.Provider != credentialProvider || start.State == "" || !start.ExpiresAt.After(time.Now()) {
		t.Fatalf("start = %+v", start)
	}
	key, err := loadStateKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := openState(key, start.State)
	if err != nil {
		t.Fatal(err)
	}
	if state.Site != siteWorkBuddy {
		t.Fatalf("state site = %q", state.Site)
	}
	if vendor, ok := peekFlow(state.Nonce); !ok || vendor != "vendor-state" {
		t.Fatalf("pending flow = %q %v", vendor, ok)
	}
	call := sender.last()
	if call.Headers.Get("X-No-Authorization") != "true" || call.Headers.Get("User-Agent") != "WorkBuddy/"+defaultAppVersion {
		t.Fatalf("start headers = %v", call.Headers)
	}
}

func TestStartLoginRejectsAnUnknownEntry(t *testing.T) {
	resetPluginState()
	_, err := startLogin(pluginapi.AuthLoginStartRequest{Provider: "qoder", Host: pluginapi.HostConfigSummary{AuthDir: t.TempDir()}}, &fakeSender{})
	if err == nil || !strings.Contains(err.Error(), "unknown login entry") {
		t.Fatalf("err = %v", err)
	}
}

func TestPollLoginReadsTheAccount(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	start := startTestLogin(t, dir, siteWorkBuddyAI)
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.Contains(req.URL, "/v2/plugin/auth/token?state=vendor-state"):
			return jsonReply(200, `{"code":0,"data":{"accessToken":"at-1","refreshToken":"rt-1","expiresIn":3600,"refreshExpiresIn":86400,"domain":"www.workbuddy.ai","tokenType":"Bearer"}}`), nil
		case strings.Contains(req.URL, "/v2/plugin/login/account?state=vendor-state"):
			if req.Headers.Get("Authorization") != "Bearer at-1" || req.Headers.Get("X-Domain") != "www.workbuddy.ai" {
				t.Fatalf("account headers = %v", req.Headers)
			}
			return jsonReply(200, `{"code":0,"data":{"uid":"u-9","nickname":"Ada","phoneNumber":"13800138000","enterpriseId":"ent-7","enterpriseName":"Acme"}}`), nil
		}
		t.Fatalf("unexpected URL %s", req.URL)
		return pluginapi.HTTPResponse{}, nil
	}}
	poll, err := pollLogin(pluginapi.AuthLoginPollRequest{State: start.State, Host: pluginapi.HostConfigSummary{AuthDir: dir}}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if poll.Status != pluginapi.AuthLoginStatusSuccess || poll.Auth.Provider != credentialProvider {
		t.Fatalf("poll = %+v", poll)
	}
	if poll.Auth.Label != "Ada · Acme" || poll.Auth.Metadata["oauth_provider"] != siteWorkBuddyAI {
		t.Fatalf("auth = %+v", poll.Auth)
	}
	var c credential
	if err := json.Unmarshal(poll.Auth.StorageJSON, &c); err != nil {
		t.Fatal(err)
	}
	if c.Site != siteWorkBuddyAI || c.UID != "u-9" || c.Access != "at-1" || c.Refresh != "rt-1" || c.Domain != "www.workbuddy.ai" {
		t.Fatalf("credential = %+v", c)
	}
	if c.Expires <= time.Now().UnixMilli() || c.RefreshExpires <= c.Expires {
		t.Fatalf("expiry = %+v", c)
	}
	if _, ok := peekFlow(mustNonce(t, dir, start.State)); ok {
		t.Fatal("a finished flow stayed pending")
	}
}

func TestPollLoginStaysPending(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	start := startTestLogin(t, dir, siteWorkBuddy)
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":11217,"msg":"the sign-in is not finished"}`), nil
	}}
	poll, err := pollLogin(pluginapi.AuthLoginPollRequest{State: start.State, Host: pluginapi.HostConfigSummary{AuthDir: dir}}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if poll.Status != pluginapi.AuthLoginStatusPending || len(poll.Auth.StorageJSON) != 0 {
		t.Fatalf("poll = %+v", poll)
	}
}

func TestPollLoginEndsAFlowItCannotResume(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	start := startTestLogin(t, dir, siteWorkBuddy)
	flowMu.Lock()
	pendingFlows = map[string]pendingFlow{}
	flowMu.Unlock()
	denialMu.Lock()
	denials = map[string]map[string]modelDenial{}
	denialMu.Unlock()
	poll, err := pollLogin(pluginapi.AuthLoginPollRequest{State: start.State, Host: pluginapi.HostConfigSummary{AuthDir: dir}}, &fakeSender{})
	if err != nil {
		t.Fatal(err)
	}
	if poll.Status != pluginapi.AuthLoginStatusError || !strings.Contains(poll.Message, "sign in again") {
		t.Fatalf("poll = %+v", poll)
	}
}

func TestHostRefreshSchedule(t *testing.T) {
	c := testAccount(t)
	c.Refresh = "test-refresh"
	c.Expires = time.Now().Add(time.Hour).UnixMilli()
	a := authFor(c)
	raw := map[string]any{}
	_ = json.Unmarshal(a.StorageJSON, &raw)
	raw["type"] = credentialProvider
	parsed := parseAuth(pluginapi.AuthParseRequest{RawJSON: mustJSON(t, raw)})
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"accessToken":"new","refreshToken":"rotated","expiresIn":3600}}`), nil
	}}
	resp, err := refreshCredential(pluginapi.AuthRefreshRequest{StorageJSON: a.StorageJSON}, sender)
	if err != nil {
		t.Fatal(err)
	}
	for _, auth := range []pluginapi.AuthData{a, parsed.Auth, resp.Auth} {
		rawInterval := auth.Attributes["refresh_interval"]
		interval, err := time.ParseDuration(rawInterval)
		if err != nil || interval < 54*time.Minute || interval > 55*time.Minute {
			t.Errorf("invalid host refresh interval %v", interval)
		}
		if interval != interval.Truncate(time.Second) || strings.Contains(rawInterval, ".") {
			t.Errorf("refresh_interval not rounded to whole seconds: %q", rawInterval)
		}
		for _, k := range []string{"refresh", "refresh_token", "access", "access_token"} {
			if _, ok := auth.Metadata[k]; ok {
				t.Errorf("credential in metadata: %s", k)
			}
		}
	}
	c.Refresh = ""
	if !authFor(c).NextRefreshAfter.IsZero() {
		t.Error("scheduled a non-renewable credential")
	}
}

func TestScheduleRefreshRespectsRefreshExpires(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name              string
		accessRemaining   time.Duration
		refreshRemaining  time.Duration
		wantInterval      time.Duration
		wantBeforeRefresh bool
	}{
		{
			name:              "refresh expires sooner than access token",
			accessRemaining:   time.Hour,
			refreshRemaining:  10 * time.Minute,
			wantInterval:      5 * time.Minute,
			wantBeforeRefresh: true,
		},
		{
			name:              "refresh expires within refreshLead but above 1m floor",
			accessRemaining:   time.Hour,
			refreshRemaining:  3 * time.Minute,
			wantInterval:      time.Minute,
			wantBeforeRefresh: true,
		},
		{
			name:              "refresh expires under 1m floor must stay strictly before refresh expiry",
			accessRemaining:   time.Hour,
			refreshRemaining:  40 * time.Second,
			wantInterval:      20 * time.Second,
			wantBeforeRefresh: true,
		},
		{
			name:              "unknown access expiry with soon refresh expiry schedules before refresh expiry",
			accessRemaining:   0,
			refreshRemaining:  30 * time.Second,
			wantInterval:      15 * time.Second,
			wantBeforeRefresh: true,
		},
		{
			name:              "unknown access expiry with long refresh expiry keeps refreshLead",
			accessRemaining:   0,
			refreshRemaining:  24 * time.Hour,
			wantInterval:      refreshLead,
			wantBeforeRefresh: true,
		},
		{
			name:              "sub-second refresh remaining stays strictly before refresh expiry",
			accessRemaining:   time.Hour,
			refreshRemaining:  500 * time.Millisecond,
			wantInterval:      250 * time.Millisecond,
			wantBeforeRefresh: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testAccount(t)
			c.Refresh = "rt-live"
			if tc.accessRemaining > 0 {
				c.Expires = now.Add(tc.accessRemaining).UnixMilli()
			} else {
				c.Expires = 0
			}
			refreshAt := now.Add(tc.refreshRemaining)
			c.RefreshExpires = refreshAt.UnixMilli()

			var auth pluginapi.AuthData
			scheduleRefreshAt(&auth, c, now)
			interval, err := time.ParseDuration(auth.Attributes["refresh_interval"])
			if err != nil {
				t.Fatalf("invalid refresh_interval %q: %v", auth.Attributes["refresh_interval"], err)
			}
			if interval != tc.wantInterval {
				t.Fatalf("refresh_interval = %v, want %v", interval, tc.wantInterval)
			}
			if tc.wantBeforeRefresh {
				if !auth.NextRefreshAfter.Before(refreshAt) {
					t.Fatalf("NextRefreshAfter %v is not before RefreshExpires %v", auth.NextRefreshAfter, refreshAt)
				}
				if !now.Add(interval).Before(refreshAt) {
					t.Fatalf("now+interval %v is not before RefreshExpires %v", now.Add(interval), refreshAt)
				}
			}
		})
	}
}

func TestRefreshWithoutExpiryDropsStaleDeadline(t *testing.T) {
	c := testAccount(t)
	c.Expires = time.Now().Add(refreshLead).UnixMilli()
	c.RefreshExpires = time.Now().Add(24 * time.Hour).UnixMilli()
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"accessToken":"new"}}`), nil
	}}
	resp, err := refreshCredential(pluginapi.AuthRefreshRequest{StorageJSON: authFor(c).StorageJSON}, sender)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readCredential(resp.Auth.StorageJSON)
	if err != nil || !got.expiry().IsZero() || got.Refresh != c.Refresh || got.RefreshExpires != c.RefreshExpires {
		t.Fatalf("unexpected credential lifetime after rotation: expiry=%v, err=%v", got.expiry(), err)
	}
	if interval := resp.Auth.Attributes["refresh_interval"]; interval != refreshLead.String() {
		t.Fatalf("unknown expiry: refresh_interval=%q", interval)
	}

	// Rotating the refresh token without a new refresh expiry must clear the old deadline.
	rotatedSender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"accessToken":"new-2","refreshToken":"rt-rotated"}}`), nil
	}}
	resp, err = refreshCredential(pluginapi.AuthRefreshRequest{StorageJSON: authFor(c).StorageJSON}, rotatedSender)
	if err != nil {
		t.Fatal(err)
	}
	got, err = readCredential(resp.Auth.StorageJSON)
	if err != nil || got.Refresh != "rt-rotated" || got.RefreshExpires != 0 {
		t.Fatalf("rotated refresh token kept stale RefreshExpires: %+v (err=%v)", got, err)
	}
}

func TestRefreshRotatesTokens(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if !strings.HasSuffix(req.URL, "/v2/plugin/auth/token/refresh") {
			t.Fatalf("refresh URL = %s", req.URL)
		}
		if req.Headers.Get("X-Refresh-Token") != "rt-old" || req.Headers.Get("X-Auth-Refresh-Source") != "plugin" {
			t.Fatalf("refresh headers = %v", req.Headers)
		}
		return jsonReply(200, `{"code":0,"data":{"accessToken":"at-2","refreshToken":"rt-2","expiresIn":3600}}`), nil
	}}
	resp, err := refreshCredential(pluginapi.AuthRefreshRequest{AuthID: "workbuddy-x.json", StorageJSON: testCredential(siteWorkBuddy)}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var c credential
	if err := json.Unmarshal(resp.Auth.StorageJSON, &c); err != nil {
		t.Fatal(err)
	}
	if c.Access != "at-2" || c.Refresh != "rt-2" || c.Expires <= time.Now().UnixMilli() {
		t.Fatalf("credential = %+v", c)
	}
	if resp.NextRefreshAfter.IsZero() || resp.Auth.NextRefreshAfter.IsZero() {
		t.Fatal("no next refresh was scheduled")
	}
}

// A refresh replaces the auth record CPA persists, and its merge treats a field
// the refresh omits as deleted. The host-managed metadata must therefore
// survive a token rotation, or the note (and every other management field)
// disappears from the credential.
func TestRefreshPreservesManagementFields(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"accessToken":"at-2","refreshToken":"rt-2","expiresIn":3600}}`), nil
	}}
	metadata := map[string]any{
		"note":            "work account",
		"prefix":          "w",
		"priority":        7,
		"weight":          3,
		"proxy_url":       "http://proxy.test:8080",
		"disable_cooling": true,
		"websockets":      false,
		"using_api":       true,
		"expired":         "2030-01-01T00:00:00Z",
		"request_retry":   2,
		"headers":         map[string]any{"X-Test": "1"},
		"excluded_models": []any{"m1"},
		"model_aliases":   []any{map[string]any{"name": "m", "alias": "a"}},

		"request_scoped_errors": []any{map[string]any{"status": 403, "match": []any{"(11128"}, "action": "continue"}},
	}
	resp, err := refreshCredential(pluginapi.AuthRefreshRequest{AuthID: "workbuddy-x.json", StorageJSON: testCredential(siteWorkBuddyAI), Metadata: metadata}, sender)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range metadata {
		if got := resp.Auth.Metadata[key]; !reflect.DeepEqual(got, want) {
			t.Fatalf("metadata[%q] = %#v, want %#v", key, got, want)
		}
	}
	if got := resp.Auth.Metadata["type"]; got != credentialProvider {
		t.Fatalf("type = %#v", got)
	}
	if _, ok := resp.Auth.Metadata["access"]; ok {
		t.Fatal("refresh echoed the credential into metadata")
	}
}

func TestRefreshSpendsOneTokenOnce(t *testing.T) {
	resetPluginState()
	release := make(chan struct{})
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		<-release
		return jsonReply(200, `{"code":0,"data":{"accessToken":"at-2","refreshToken":"rt-2"}}`), nil
	}}
	storage := testCredential(siteWorkBuddy)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := refreshCredential(pluginapi.AuthRefreshRequest{AuthID: "workbuddy-x.json", StorageJSON: storage}, sender); err != nil {
				t.Error(err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if sender.count() != 1 {
		t.Fatalf("refresh tokens spent %d times", sender.count())
	}
}

func TestRefreshRefusedEndsTheSignIn(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(401, `{"code":401,"msg":"invalid_grant"}`), nil
	}}
	_, err := refreshCredential(pluginapi.AuthRefreshRequest{AuthID: "a.json", StorageJSON: testCredential(siteWorkBuddy)}, sender)
	var expired *expiredError
	if !errors.As(err, &expired) {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(err.Error(), "sign in again") {
		t.Fatalf("message = %q", err.Error())
	}
}

func TestModelsComeFromTheProductConfig(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if !strings.HasSuffix(req.URL, "/v3/config") {
			t.Fatalf("config URL = %s", req.URL)
		}
		if !strings.HasPrefix(req.Headers.Get("User-Agent"), "WorkBuddy/") {
			t.Fatalf("config User-Agent = %q", req.Headers.Get("User-Agent"))
		}
		return jsonReply(200, `{"code":0,"data":{
			"agents":[{"name":"cli","models":["glm-5.3","claude-opus-5.5","plain-1"]},{"name":"other","models":["ignored"]}],
			"models":[
				{"id":"glm-5.3","name":"GLM-5.3","maxInputTokens":1000000,"maxOutputTokens":32000,"supportsImages":true,"supportsReasoning":true,"reasoning":{"supportedEfforts":["low","high"],"defaultEffort":"high","canDisableThinking":true}},
				{"id":"claude-opus-5.5","name":"Claude Opus 5.5","maxInputTokens":200000,"supportsImages":true},
				{"id":"plain-1","name":"Plain","maxInputTokens":64000}
			]}}`), nil
	}}
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: testCredential(siteWorkBuddy)}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "glm-5.3,plain-1" {
		t.Fatalf("models = %v", ids)
	}
	glm := out.Models[0]
	if glm.ContextLength != 1000000 || glm.OutputTokenLimit != 32000 || glm.Thinking == nil {
		t.Fatalf("glm = %+v", glm)
	}
	if strings.Join(glm.Thinking.Levels, ",") != "none,low,high" {
		t.Fatalf("levels = %v", glm.Thinking.Levels)
	}
	if len(glm.SupportedInputModalities) != 2 {
		t.Fatalf("glm modalities = %v", glm.SupportedInputModalities)
	}
	if len(out.Models[1].SupportedInputModalities) != 1 || out.Models[1].Thinking != nil {
		t.Fatalf("plain = %+v", out.Models[1])
	}
}

func TestModelsKeepGLMTextOnlyOnTheAI(t *testing.T) {
	resetPluginState()
	for _, m := range fallbackModels(mustSpec(t, siteWorkBuddyAI)) {
		if m.Key == "glm-5.3" && m.Images {
			t.Fatal("the international build's GLM models are advertised with images")
		}
	}
	if !textOnly(mustSpec(t, siteWorkBuddyAI), "glm-5.3") || textOnly(mustSpec(t, siteWorkBuddy), "glm-5.3") {
		t.Fatal("text-only is not per build")
	}
	if !messagesOnly(mustSpec(t, siteWorkBuddy), "claude-opus-5.5") || messagesOnly(mustSpec(t, siteWorkBuddyAI), "claude-opus-5.5") {
		t.Fatal("messages-only is not per build")
	}
}

func TestExecuteAggregatesTheStream(t *testing.T) {
	resetPluginState()
	var upstream pluginapi.HTTPRequest
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.HasSuffix(req.URL, "/v3/config"):
			return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3","name":"GLM-5.3","maxInputTokens":1000000,"maxReasoningEfforts":[]}]}}`), nil
		case strings.HasSuffix(req.URL, "/v2/chat/completions"):
			upstream = req
			return pluginapi.HTTPResponse{
				StatusCode: 200,
				Headers:    http.Header{"Content-Type": {"text/event-stream"}},
				Body: []byte("data: {\"id\":\"chat-1\",\"model\":\"glm-5.3\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello \"}}]}\n\n" +
					"data: {\"id\":\"chat-1\",\"model\":\"glm-5.3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: {\"id\":\"chat-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2,\"total_tokens\":11,\"credit\":0.01}}\n\n" +
					"data: [DONE]\n\n"),
			}, nil
		}
		t.Fatalf("unexpected URL %s", req.URL)
		return pluginapi.HTTPResponse{}, nil
	}}
	body, _ := json.Marshal(map[string]any{
		"model":                 "glm-5.3",
		"max_completion_tokens": 512,
		"messages":              []map[string]any{{"role": "user", "content": "say hello"}},
	})
	resp, err := execute(pluginapi.ExecutorRequest{
		AuthID:      "workbuddy-x.json",
		Model:       "glm-5.3",
		Payload:     body,
		StorageJSON: testCredential(siteWorkBuddy),
		Headers:     http.Header{"X-Session-Id": {"sess-1"}},
	}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "chat.completion" || out.Model != "glm-5.3" || len(out.Choices) != 1 {
		t.Fatalf("completion = %s", resp.Payload)
	}
	if out.Choices[0].Message.Content != "Hello world" || out.Choices[0].FinishReason != "stop" {
		t.Fatalf("message = %+v", out.Choices[0])
	}
	if out.Usage["total_tokens"] != float64(11) || out.Usage["credit"] != 0.01 {
		t.Fatalf("usage = %v", out.Usage)
	}
	wire, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Measurements json.RawMessage `json:"usage_measurements"`
	}
	if err := json.Unmarshal(wire, &result); err != nil {
		t.Fatal(err)
	}
	if got := string(result.Measurements); got != `[{"name":"credits","value":0.01,"unit":"credits"}]` {
		t.Fatalf("usage_measurements = %s", got)
	}
	var sent map[string]any
	if err := json.Unmarshal(upstream.Body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent["stream"] != true || sent["max_tokens"] != float64(512) || sent["max_completion_tokens"] != nil {
		t.Fatalf("upstream body = %v", sent)
	}
	options, _ := sent["stream_options"].(map[string]any)
	if options["include_usage"] != true {
		t.Fatalf("stream options = %v", sent["stream_options"])
	}
	messages := sent["messages"].([]any)
	if len(messages) != 2 || messages[0].(map[string]any)["role"] != "system" {
		t.Fatalf("messages = %v", messages)
	}
	h := upstream.Headers
	if h.Get("Authorization") != "Bearer at-test-token" || h.Get("X-User-Id") != "user-1" || h.Get("X-Domain") != "copilot.tencent.com" {
		t.Fatalf("auth headers = %v", h)
	}
	if h.Get("X-Agent-Type") != "main" || h.Get("X-Agent-Runtime") != "local-agent" || h.Get("X-Stainless-Runtime") != "node" {
		t.Fatalf("agent headers = %v", h)
	}
	if len(h.Get("X-Conversation-ID")) != 32 || h.Get("X-Conversation-Message-ID") != h.Get("X-Request-ID") {
		t.Fatalf("conversation headers = %v", h)
	}
}

func TestExecuteMapsRefusals(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.HasSuffix(req.URL, "/v3/config"):
			return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["gpt-5.5"]}],"models":[{"id":"gpt-5.5"}]}}`), nil
		default:
			return jsonReply(429, `{"code":14018,"msg":"usage exceeds frequency limit, your usage will reset at 2026-11-02 19:17:02 UTC+8"}`), nil
		}
	}}
	body, _ := json.Marshal(map[string]any{"model": "gpt-5.5", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := execute(pluginapi.ExecutorRequest{Model: "gpt-5.5", Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(perr.Message, "reset at") {
		t.Fatalf("message = %q", perr.Message)
	}
}

func TestChannelRefusalLeavesCredentialSelectionToCPA(t *testing.T) {
	resetPluginState()
	chats := 0
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, modelsPath) {
			return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
		}
		chats++
		if chats == 1 {
			return jsonReply(400, `{"code":11128,"msg":"channel refused"}`), nil
		}
		return jsonReply(200, `data: {"choices":[{"delta":{"content":"ok"}}]}`), nil
	}}
	req := pluginapi.ExecutorRequest{
		AuthID: "first", StorageJSON: testCredential(siteWorkBuddy), Model: "glm-5.3",
		Payload:  []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		Metadata: map[string]any{"request_id": "same-request"},
	}
	_, err := execute(req, sender)
	var detail *pluginabi.Error
	if !errors.As(err, &detail) || detail.Code != "forbidden" || detail.HTTPStatus != 403 || detail.CredentialScoped || detail.Retryable || chats != 1 {
		t.Fatalf("first dispatch: calls=%d, err=%v", chats, err)
	}
	// Only a new host dispatch may try another credential, even with the same lifecycle ID.
	c := testAccount(t)
	c.UID = "other"
	req.AuthID = "second"
	req.StorageJSON = mustJSON(t, c)
	out, err := execute(req, sender)
	if err != nil || chats != 2 || !strings.Contains(string(out.Payload), `"content":"ok"`) {
		t.Fatalf("second host dispatch: calls=%d, err=%v", chats, err)
	}
}

func TestExecuteChannelCheck11128RescueAndMemoization(t *testing.T) {
	modelConfig := jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["deepseek-v4.1-flash"]}],"models":[{"id":"deepseek-v4.1-flash"}]}}`)

	t.Run("comma rescue succeeds and memoizes for subsequent turns", func(t *testing.T) {
		resetPluginState()
		chats := 0
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, modelsPath) {
				return modelConfig, nil
			}
			chats++
			if strings.Contains(string(req.Body), "You are a coding agent built on CustomTool.") {
				return jsonReply(400, `{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`), nil
			}
			if !strings.Contains(string(req.Body), "You are a coding agent, built on CustomTool.") {
				t.Fatalf("unexpected rescued body: %s", req.Body)
			}
			return jsonReply(200, "data: {\"choices\":[{\"delta\":{\"content\":\"rescued\"},\"finish_reason\":\"stop\"}]}\n\n"), nil
		}}
		req := pluginapi.ExecutorRequest{
			AuthID: "cn-1", StorageJSON: testCredential(siteWorkBuddy), Model: "deepseek-v4.1-flash",
			Payload: []byte(`{"messages":[{"role":"system","content":"You are a coding agent built on CustomTool."},{"role":"user","content":"hi"}]}`),
		}
		out, err := execute(req, sender)
		if err != nil || chats != 2 || !strings.Contains(string(out.Payload), `"content":"rescued"`) {
			t.Fatalf("first turn: chats=%d err=%v payload=%s", chats, err, out.Payload)
		}
		// Second turn with the same system prompt applies commaPaused upfront without a 11128 round-trip.
		out, err = execute(req, sender)
		if err != nil || chats != 3 || !strings.Contains(string(out.Payload), `"content":"rescued"`) {
			t.Fatalf("second turn: chats=%d err=%v payload=%s", chats, err, out.Payload)
		}
	})

	t.Run("systemAsUser rescue succeeds for custom persona and memoizes", func(t *testing.T) {
		resetPluginState()
		chats := 0
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, modelsPath) {
				return modelConfig, nil
			}
			chats++
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.Unmarshal(req.Body, &body)
			if len(body.Messages) > 0 && body.Messages[0].Role == "system" && strings.Contains(body.Messages[0].Content, "Secret Persona Rules") {
				return jsonReply(400, `{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`), nil
			}
			if len(body.Messages) < 2 || body.Messages[0].Content != defaultSystem || !strings.Contains(body.Messages[1].Content, "<instructions>\nSecret Persona Rules\n</instructions>") {
				t.Fatalf("unexpected moved body: %s", req.Body)
			}
			return jsonReply(200, "data: {\"choices\":[{\"delta\":{\"content\":\"moved-ok\"},\"finish_reason\":\"stop\"}]}\n\n"), nil
		}}
		req := pluginapi.ExecutorRequest{
			AuthID: "cn-1", StorageJSON: testCredential(siteWorkBuddy), Model: "deepseek-v4.1-flash",
			Payload: []byte(`{"messages":[{"role":"system","content":"Secret Persona Rules"},{"role":"user","content":"hello"}]}`),
		}
		out, err := execute(req, sender)
		if err != nil || chats != 2 || !strings.Contains(string(out.Payload), `"content":"moved-ok"`) {
			t.Fatalf("first turn: chats=%d err=%v payload=%s", chats, err, out.Payload)
		}
		// Second turn goes directly with systemAsUser.
		out, err = execute(req, sender)
		if err != nil || chats != 3 || !strings.Contains(string(out.Payload), `"content":"moved-ok"`) {
			t.Fatalf("second turn: chats=%d err=%v payload=%s", chats, err, out.Payload)
		}
	})

	t.Run("persistent 11128 after rescue returns 403 forbidden without caching", func(t *testing.T) {
		resetPluginState()
		chats := 0
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, modelsPath) {
				return modelConfig, nil
			}
			chats++
			return jsonReply(400, `{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`), nil
		}}
		req := pluginapi.ExecutorRequest{
			AuthID: "cn-1", StorageJSON: testCredential(siteWorkBuddy), Model: "deepseek-v4.1-flash",
			Payload: []byte(`{"messages":[{"role":"system","content":"Custom system text"},{"role":"user","content":"hi"}]}`),
		}
		_, err := execute(req, sender)
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.Code != "forbidden" || detail.HTTPStatus != http.StatusForbidden || chats != 2 {
			t.Fatalf("chats=%d err=%#v", chats, err)
		}
		promptKey := systemPromptKey(siteWorkBuddy, chatOf(t, string(req.Payload)))
		if got := lookupPromptRescue(promptKey); got != rescueNone {
			t.Fatalf("failed rescue was cached: %v", got)
		}
	})

	t.Run("structural 11128 first message is not system prompt does not retry", func(t *testing.T) {
		resetPluginState()
		chats := 0
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, modelsPath) {
				return modelConfig, nil
			}
			chats++
			return jsonReply(400, `{"code":11128,"msg":"first message is not system prompt"}`), nil
		}}
		req := pluginapi.ExecutorRequest{
			AuthID: "cn-1", StorageJSON: testCredential(siteWorkBuddy), Model: "deepseek-v4.1-flash",
			Payload: []byte(`{"messages":[{"role":"system","content":"Custom system text"},{"role":"user","content":"hi"}]}`),
		}
		_, err := execute(req, sender)
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.Code != pluginabi.ErrorCodeRequestScoped || detail.HTTPStatus != http.StatusBadRequest || chats != 1 {
			t.Fatalf("chats=%d err=%#v", chats, err)
		}
	})
}

func TestExecuteStreamChannelCheck11128Rescue(t *testing.T) {
	modelConfig := jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["deepseek-v4.1-flash"]}],"models":[{"id":"deepseek-v4.1-flash"}]}}`)
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return modelConfig, nil
	}}

	t.Run("HTTP 400 JSON 11128 rescues via systemAsUser before opening stream", func(t *testing.T) {
		resetPluginState()
		origOpen, origRead, origEmit, origFinished := openHTTPStream, readStreamChunk, emitStreamFrame, pumpFinished
		t.Cleanup(func() {
			openHTTPStream, readStreamChunk, emitStreamFrame, pumpFinished = origOpen, origRead, origEmit, origFinished
		})

		opens := 0
		openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
			opens++
			if opens == 1 {
				return hostStreamResponse{StatusCode: 400, Headers: http.Header{"Content-Type": {"application/json"}}, StreamID: "s-refuse"}, nil
			}
			var sent struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(plan.HTTP.Body, &sent); err != nil {
				t.Fatalf("decode second attempt body: %v", err)
			}
			if len(sent.Messages) < 2 || sent.Messages[0].Content != defaultSystem || !strings.Contains(sent.Messages[1].Content, "<instructions>\nCustom stream rules\n</instructions>") {
				t.Fatalf("second attempt did not move system to user: %s", plan.HTTP.Body)
			}
			return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "s-ok"}, nil
		}
		readStreamChunk = func(id string) (hostReadResponse, error) {
			if id == "s-refuse" {
				return hostReadResponse{Payload: []byte(`{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`), Done: true}, nil
			}
			return hostReadResponse{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"stream-rescued\"},\"finish_reason\":\"stop\"}]}\n\n"), Done: true}, nil
		}
		var outMu sync.Mutex
		var frames []string
		emitStreamFrame = func(_ string, payload []byte, _ []usageMeasurement) error {
			outMu.Lock()
			frames = append(frames, string(payload))
			outMu.Unlock()
			return nil
		}
		done := make(chan string, 2)
		pumpFinished = func(source string) { done <- source }

		payload := []byte(`{"messages":[{"role":"system","content":"Custom stream rules"},{"role":"user","content":"hi"}]}`)
		if _, err := executeStream(pluginapi.ExecutorRequest{AuthID: "cn-s1", Model: "deepseek-v4.1-flash", Payload: payload, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "out-1", sender); err != nil {
			t.Fatalf("executeStream error: %v", err)
		}
		select {
		case src := <-done:
			if src != "s-ok" {
				t.Fatalf("finished stream = %q, want s-ok", src)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("rescued stream did not finish")
		}
		outMu.Lock()
		joined := strings.Join(frames, "")
		outMu.Unlock()
		if opens != 2 || !strings.Contains(joined, `"content":"stream-rescued"`) {
			t.Fatalf("opens=%d frames=%q", opens, joined)
		}
	})

	t.Run("HTTP 200 SSE first-frame 11128 rescues cleanly without leaking gate", func(t *testing.T) {
		resetPluginState()
		origOpen, origRead, origEmit, origFinished := openHTTPStream, readStreamChunk, emitStreamFrame, pumpFinished
		t.Cleanup(func() {
			openHTTPStream, readStreamChunk, emitStreamFrame, pumpFinished = origOpen, origRead, origEmit, origFinished
		})

		opens := 0
		openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
			opens++
			if opens == 1 {
				return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "s-sse-refuse"}, nil
			}
			return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "s-sse-ok"}, nil
		}
		readStreamChunk = func(id string) (hostReadResponse, error) {
			if id == "s-sse-refuse" {
				return hostReadResponse{Payload: []byte("data: {\"code\":11128,\"msg\":\"Illegal API invocation from an unapproved channel\"}\n\n"), Done: true}, nil
			}
			return hostReadResponse{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"sse-rescued\"},\"finish_reason\":\"stop\"}]}\n\n"), Done: true}, nil
		}
		var outMu sync.Mutex
		var frames []string
		emitStreamFrame = func(_ string, payload []byte, _ []usageMeasurement) error {
			outMu.Lock()
			frames = append(frames, string(payload))
			outMu.Unlock()
			return nil
		}
		done := make(chan string, 4)
		pumpFinished = func(source string) { done <- source }

		payload := []byte(`{"messages":[{"role":"system","content":"Custom SSE rules"},{"role":"user","content":"hi"}]}`)
		if _, err := executeStream(pluginapi.ExecutorRequest{AuthID: "cn-s2", Model: "deepseek-v4.1-flash", Payload: payload, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "out-2", sender); err != nil {
			t.Fatalf("executeStream error: %v", err)
		}
		gotOK := false
		deadline := time.After(2 * time.Second)
		for !gotOK {
			select {
			case src := <-done:
				if src == "s-sse-ok" {
					gotOK = true
				}
			case <-deadline:
				t.Fatal("rescued SSE stream did not finish")
			}
		}
		outMu.Lock()
		joined := strings.Join(frames, "")
		outMu.Unlock()
		if opens != 2 || !strings.Contains(joined, `"content":"sse-rescued"`) {
			t.Fatalf("opens=%d frames=%q", opens, joined)
		}
		// Gate must be completely released after both attempts finish.
		gateMu.Lock()
		active := gates["cn-s2"].active
		gateMu.Unlock()
		if active != 0 {
			t.Fatalf("credential gate leaked: active = %d", active)
		}
	})
}

func TestExecutePreservesRefusalInOKResponse(t *testing.T) {
	resetPluginState()
	const refusal = `{"error":{"data":{"code":11128,"msg":"invalid data: channel refused","requestId":"trace-123"}}}`
	for _, raw := range []string{refusal, "data: " + refusal + "\n\n"} {
		sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/v3/config") {
				return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
			}
			return jsonReply(200, raw), nil
		}}
		_, err := execute(pluginapi.ExecutorRequest{Model: "glm-5.3", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`), StorageJSON: testCredential(siteWorkBuddy)}, sender)
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.Code != "forbidden" || !strings.Contains(detail.Message, "upstream HTTP 200") || !strings.Contains(detail.Message, "trace-123") {
			t.Fatalf("unexpected refusal for %q: %#v", raw, err)
		}
	}
}

func TestEmptyStreamDoesNotExposeRawEvents(t *testing.T) {
	reply := upstreamResponse{credential: testAccount(t), status: http.StatusOK}
	_, _, _, err := reply.aggregateStream([]byte(": upstream comment\n\ndata: [DONE]\n\n"))
	var detail *pluginabi.Error
	if !errors.As(err, &detail) || detail.HTTPStatus != http.StatusBadGateway || strings.Contains(detail.Message, "upstream comment") || strings.Contains(detail.Message, "[DONE]") {
		t.Fatalf("empty stream: %v", err)
	}
}

func TestStreamRefusalAfterContentStopsDelivery(t *testing.T) {
	var emitted int
	var detail *pluginabi.Error
	emitStreamFrame = func(string, []byte, []usageMeasurement) error { emitted++; return nil }
	closeHostStreamWith = func(_, _ string, err error) { errors.As(err, &detail) }
	defer func() {
		emitStreamFrame = emitStreamChunk
		closeHostStreamWith = closeStreamWithError
	}()
	pump := streamPump{reply: upstreamResponse{credential: testAccount(t), status: 200}}
	frames := pump.buffer.push([]byte(`data: {"choices":[{"delta":{"content":"ok"}}]}

data: {"code":11128,"msg":"Illegal API invocation from an unapproved channel","usage":{"credit":"0"}}

`))
	if pump.deliver(frames) || emitted != 1 || detail == nil || detail.Code != "forbidden" {
		t.Fatalf("emitted %d frames, detail = %#v", emitted, detail)
	}
}

func TestExecuteRejectsUnknownModels(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["gpt-5.5"]}],"models":[{"id":"gpt-5.5"}]}}`), nil
	}}
	body, _ := json.Marshal(map[string]any{"model": "nope", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := execute(pluginapi.ExecutorRequest{Model: "nope", Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusBadRequest || perr.Code != "unknown_model" {
		t.Fatalf("err = %#v", err)
	}
}

func TestExecuteStreamForwardsFrames(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
	}}
	chunks := [][]byte{
		[]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n"),
		[]byte("\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"),
	}
	next := 0
	var emitted [][]byte
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	var sentPlan requestPlan
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		sentPlan = plan
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		if next >= len(chunks) {
			t.Error("host stream read again after Done")
			return hostReadResponse{Done: true}, nil
		}
		chunk := chunks[next]
		next++
		return hostReadResponse{Payload: chunk, Done: next == len(chunks)}, nil
	}
	emitStreamFrame = func(id string, payload []byte, measurements []usageMeasurement) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		if len(measurements) != 0 {
			t.Errorf("stream without credit field reported measurements: %v", measurements)
		}
		return nil
	}
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	out, err := executeStream(pluginapi.ExecutorRequest{Model: "glm-5.3", Stream: true, Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "stream-out", sender)
	if err != nil {
		t.Fatal(err)
	}
	if out["headers"] == nil {
		t.Fatal("no response headers")
	}
	var upstream map[string]any
	if err := json.Unmarshal(sentPlan.HTTP.Body, &upstream); err != nil {
		t.Fatal(err)
	}
	streamOpts, _ := upstream["stream_options"].(map[string]any)
	if streamOpts["include_usage"] != true {
		t.Fatalf("streaming stream_options = %v, want include_usage=true", upstream["stream_options"])
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream pump never returned")
	}
	if len(emitted) != 2 {
		t.Fatalf("emitted %d frames, want 2: %q", len(emitted), emitted)
	}
	for i, frame := range emitted {
		if !strings.HasPrefix(string(frame), "data: ") || !strings.HasSuffix(string(frame), "\n\n") {
			t.Fatalf("frame %d lacks SSE framing: %q", i, frame)
		}
		if strings.HasPrefix(string(frame), "data: data:") {
			t.Fatalf("frame %d is double-framed: %q", i, frame)
		}
	}
	joined := string(bytesJoin(emitted))
	if !strings.Contains(joined, "\"content\":\"Hi\"") {
		t.Fatalf("frames = %q", joined)
	}
	// The host owns stream termination and writes [DONE] itself.
	if strings.Contains(joined, "[DONE]") {
		t.Fatalf("frames forwarded [DONE]: %q", joined)
	}
}

func TestExecuteStreamFramesTailAndPrefixedEvents(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
	}}
	// First event carries an event: field; last event lacks the trailing blank line.
	chunks := [][]byte{
		[]byte("event: chunk\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"}}]}\n\n"),
		[]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"credit\":"),
		[]byte("0}}"),
	}
	next := 0
	var emitted [][]byte
	var emittedMeasurements [][]usageMeasurement
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		if next >= len(chunks) {
			return hostReadResponse{Done: true}, nil
		}
		chunk := chunks[next]
		next++
		return hostReadResponse{Payload: chunk, Done: next == len(chunks)}, nil
	}
	emitStreamFrame = func(id string, payload []byte, measurements []usageMeasurement) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		emittedMeasurements = append(emittedMeasurements, measurements)
		return nil
	}
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	if _, err := executeStream(pluginapi.ExecutorRequest{Model: "glm-5.3", Stream: true, Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "stream-out", sender); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream pump never returned")
	}
	if len(emitted) != 2 {
		t.Fatalf("emitted %d frames, want 2: %q", len(emitted), emitted)
	}
	want0 := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"}}]}\n\n"
	want1 := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"credit\":0}}\n\n"
	if string(emitted[0]) != want0 || string(emitted[1]) != want1 {
		t.Fatalf("emitted = %q / %q, want %q / %q", emitted[0], emitted[1], want0, want1)
	}
	if got, err := json.Marshal(emittedMeasurements); err != nil || string(got) != `[null,[{"name":"credits","value":0,"unit":"credits"}]]` {
		t.Fatalf("measurements by frame = %s (err %v)", got, err)
	}
}

func TestStreamWithoutSSEEvents(t *testing.T) {
	old := readStreamChunk
	defer func() { readStreamChunk = old }()
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"code":11128,"msg":"channel refused"}`, 403},
		{"  {\n\n\"code\":11128,\"msg\":\"data: refused\"}\n\n", 403},
		{": heartbeat\n\ndata: [DONE]\n\n", 502},
		{"", 502},
	} {
		left := tc.body
		readStreamChunk = func(string) (hostReadResponse, error) {
			n := min(7, len(left))
			part := left[:n]
			left = left[n:]
			return hostReadResponse{Payload: []byte(part), Done: left == ""}, nil
		}
		p := streamPump{reply: upstreamResponse{credential: testAccount(t), status: 200}}
		_, err := p.first()
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.HTTPStatus != tc.status || (tc.status == 403 && detail.Code != "forbidden") {
			t.Errorf("%q: got %v, want %d", tc.body, err, tc.status)
		}
	}

	// A fragmented JSON refusal split across more than 8 reads must still be caught in first().
	body := `{"code":11128,"msg":"channel refused across many fragments","requestId":"trace-frag"}`
	reads := 0
	left := body
	readStreamChunk = func(string) (hostReadResponse, error) {
		reads++
		if reads <= 2 {
			return hostReadResponse{Payload: []byte("  "), Done: false}, nil
		}
		n := min(4, len(left))
		part := left[:n]
		left = left[n:]
		return hostReadResponse{Payload: []byte(part), Done: left == ""}, nil
	}
	p := streamPump{reply: upstreamResponse{credential: testAccount(t), status: 200}}
	_, err := p.first()
	var detail *pluginabi.Error
	if !errors.As(err, &detail) || detail.HTTPStatus != http.StatusForbidden || detail.Code != "forbidden" || reads <= 8 {
		t.Fatalf("fragmented JSON refusal: reads=%d err=%#v", reads, err)
	}
}

func TestStreamChoicePlaceholders(t *testing.T) {
	decode := func(raw string) any {
		t.Helper()
		var value any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, tc := range []struct{ name, input, want string }{
		{
			"reasoning",
			`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking","function_call":null},"finish_reason":""}]}`,
			`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking","function_call":null},"finish_reason":null}]}`,
		},
		{
			"stop with usage",
			`{"choices":[{"delta":{"function_call":{"arguments":"","name":""},"tool_calls":[]},"finish_reason":"stop"}],"usage":{"total_tokens":12,"credit":0.03}}`,
			`{"choices":[{"delta":{"function_call":null,"tool_calls":[]},"finish_reason":"stop"}],"usage":{"total_tokens":12,"credit":0.03}}`,
		},
		{
			"multiple choices and partial calls",
			`{"choices":[{"delta":{"function_call":{"name":"lookup","arguments":""}},"finish_reason":""},{"delta":{"function_call":{"name":"","arguments":"{"}},"finish_reason":""}],"id_ext":9007199254740993}`,
			`{"choices":[{"delta":{"function_call":{"name":"lookup","arguments":""}},"finish_reason":null},{"delta":{"function_call":{"name":"","arguments":"{"}},"finish_reason":null}],"id_ext":9007199254740993}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := string(framedEvent([]byte(tc.input)))
			data := strings.TrimSuffix(strings.TrimPrefix(frame, "data: "), "\n\n")
			if !reflect.DeepEqual(decode(data), decode(tc.want)) {
				t.Fatalf("stream data = %s, want %s", data, tc.want)
			}
		})
	}
}

func TestStreamKeepsNonPlaceholderData(t *testing.T) {
	for _, data := range []string{
		`{"choices":[{"delta":{"content":""},"finish_reason":null}]}`,
		`{"choices":[{"delta":{"function_call":{"name":"","arguments":"","extension":true}},"finish_reason":"function_call"}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"","arguments":""}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[{"finish_reason":""}]} trailing`,
	} {
		if got := string(framedEvent([]byte(data))); got != "data: "+data+"\n\n" {
			t.Errorf("unexpected rewrite of %s: %q", data, got)
		}
	}
}

func TestStreamStandaloneUsageEventEmitsMeasurementOnly(t *testing.T) {
	old := emitStreamFrame
	defer func() { emitStreamFrame = old }()
	type emittedItem struct {
		payload      []byte
		measurements []usageMeasurement
	}
	var got []emittedItem
	emitStreamFrame = func(_ string, payload []byte, measurements []usageMeasurement) error {
		got = append(got, emittedItem{
			payload:      append([]byte(nil), payload...),
			measurements: append([]usageMeasurement(nil), measurements...),
		})
		return nil
	}
	for _, usageEvent := range []string{
		`{"type":"usage","usage":{"credit":0.03}}`,
		`{"type":"usage","choices":[],"usage":{"credit":0.03}}`,
		`{"type":"usage","choices":null,"usage":{"credit":0.03}}`,
	} {
		got = nil
		raw := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
			"data: " + usageEvent + "\n\n"
		p := streamPump{reply: upstreamResponse{credential: testAccount(t), status: http.StatusOK}}
		if !p.deliver(p.buffer.push([]byte(raw))) {
			t.Fatalf("%s: deliver stopped early", usageEvent)
		}
		if len(got) != 2 {
			t.Fatalf("%s: emitted %d items, want 2: %+v", usageEvent, len(got), got)
		}
		if len(got[0].payload) == 0 || len(got[0].measurements) != 0 {
			t.Fatalf("%s: content frame = %+v", usageEvent, got[0])
		}
		if len(got[1].payload) != 0 || len(got[1].measurements) != 1 || got[1].measurements[0].Name != "credits" || *got[1].measurements[0].Value != 0.03 {
			t.Fatalf("%s: standalone usage frame = %+v", usageEvent, got[1])
		}

		// Buffered aggregation must also preserve token usage while recording standalone credits.
		buffered := "data: {\"id\":\"chat-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"id\":\"chat-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2,\"total_tokens\":11}}\n\n" +
			"data: " + usageEvent + "\n\n"
		payload, credits, _, err := (upstreamResponse{credential: testAccount(t), model: "glm-5.3", status: http.StatusOK}).aggregateStream([]byte(buffered))
		if err != nil || credits == nil || *credits != 0.03 || !strings.Contains(string(payload), `"total_tokens":11`) {
			t.Fatalf("%s: aggregateStream = %s, credits=%v, err=%v", usageEvent, payload, credits, err)
		}
	}

	// Even a non-typed trailing credit-only chunk must not clobber earlier token usage in aggregateStream.
	bufferedUntyped := "data: {\"id\":\"chat-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"chat-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2,\"total_tokens\":11}}\n\n" +
		"data: {\"id\":\"chat-1\",\"choices\":[],\"usage\":{\"credit\":0.04}}\n\n"
	payload, credits, _, err := (upstreamResponse{credential: testAccount(t), model: "glm-5.3", status: http.StatusOK}).aggregateStream([]byte(bufferedUntyped))
	if err != nil || credits == nil || *credits != 0.04 || !strings.Contains(string(payload), `"total_tokens":11`) {
		t.Fatalf("untyped trailing credit chunk clobbered usage: %s, credits=%v, err=%v", payload, credits, err)
	}
}

func TestExecuteStreamRejectsARefusalInsideAnOKStream(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
	}}
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	readStreamChunk = func(id string) (hostReadResponse, error) {
		return hostReadResponse{Payload: []byte("data: {\"code\":11128,\"msg\":\"Illegal API invocation from an unapproved channel\"}\n\n"), Done: true}, nil
	}
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := executeStream(pluginapi.ExecutorRequest{Model: "glm-5.3", Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "stream-out", sender)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("stream pump did not finish")
	}
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusForbidden || perr.Code != "forbidden" {
		t.Fatalf("err = %#v", err)
	}
}

func TestRefusedModelIsReadFromBothWordings(t *testing.T) {
	model, plan, ok := refusedModel("model [gpt-6.1-sol] is not allowed for user type [personal_free_user]")
	if !ok || model != "gpt-6.1-sol" || plan != "personal_free_user" {
		t.Fatalf("english = %q %q %v", model, plan, ok)
	}
	model, plan, ok = refusedModel("模型 [glm-5.3] 不允许当前用户类型 [personal_free_user] 使用")
	if !ok || model != "glm-5.3" || plan != "personal_free_user" {
		t.Fatalf("chinese = %q %q %v", model, plan, ok)
	}
	for _, message := range []string{
		"the model list is not allowed for user type",
		"model [not a model id] is not allowed for user type [personal_free_user]",
		"insufficient credits",
	} {
		if _, _, ok := refusedModel(message); ok {
			t.Fatalf("%q was read as a plan refusal", message)
		}
	}
}

func TestDenialsArePerAccountAndLapse(t *testing.T) {
	resetPluginState()
	one := credential{Site: siteWorkBuddyAI, UID: "u-1"}
	two := credential{Site: siteWorkBuddyAI, UID: "u-2"}
	models := []workbuddyModel{{Key: "gpt-6.1-sol"}, {Key: "gpt-5.5"}}
	denyModel(one, "GPT-6.1-SOL", "personal_free_user")
	if got := offerable(one, models); len(got) != 1 || got[0].Key != "gpt-5.5" {
		t.Fatalf("one account sees %v", got)
	}
	if got := offerable(two, models); len(got) != 2 {
		t.Fatalf("another account sees %v", got)
	}
	denialMu.Lock()
	for key, entry := range denials[listingKey(one)] {
		entry.until = time.Now().Add(-time.Minute)
		denials[listingKey(one)][key] = entry
	}
	denialMu.Unlock()
	if got := offerable(one, models); len(got) != 2 {
		t.Fatalf("a lapsed refusal still hides %v", got)
	}
}

func TestDeniedModelCannotReturnFromShippedCatalogue(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"models":[{"id":"auto"}]}}`), nil
	}}
	for _, site := range []string{siteWorkBuddy, siteWorkBuddyAI} {
		c := credential{Site: site, UID: "user-1"}
		spec := mustSpec(t, site)
		if _, ok := findModel(sender, c, spec, "glm-5.3"); !ok {
			t.Fatalf("%s: missing fallback before denial", site)
		}
		denyModel(c, "glm-5.3", "test-plan")
		if _, ok := findModel(sender, c, spec, "GLM-5.3"); ok {
			t.Errorf("%s: fallback restored a denied model", site)
		}
	}
}

func TestExcludedModelsAreNeverAdvertised(t *testing.T) {
	resetPluginState()
	if err := configure([]byte("exclude_models: [gpt-6-luna, \"GLM-5.3\"]\n")); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = configure(nil) }()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["gpt-6-luna","glm-5.3","gpt-5.5"]}],"models":[{"id":"gpt-6-luna"},{"id":"glm-5.3"},{"id":"gpt-5.5"}]}}`), nil
	}}
	storage := testCredential(siteWorkBuddyAI)
	models, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: storage}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range models.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "gpt-5.5" {
		t.Fatalf("models = %v", ids)
	}
	// A client that still asks for an excluded model (CPA may hold a cached
	// list) is answered as an unknown model, which the host reads as a
	// credential-model mismatch and routes elsewhere.
	body, _ := json.Marshal(map[string]any{"model": "gpt-6-luna", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err = execute(pluginapi.ExecutorRequest{Model: "gpt-6-luna", Payload: body, StorageJSON: storage}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.Code != "unknown_model" {
		t.Fatalf("err = %#v", err)
	}
	// The shipped fallback list honours the same configuration.
	for _, m := range staticModels().Models {
		if m.ID == "gpt-6-luna" {
			t.Fatal("the static list still advertises an excluded model")
		}
	}
}

func TestAnExcludeEntryThatIsNotAModelIdIsRefused(t *testing.T) {
	resetPluginState()
	defer func() { _ = configure(nil) }()
	for _, raw := range []string{
		"exclude_models: [\"not a model id\"]\n",
		"exclude_models: [\"gpt-6-luna/../x\"]\n",
	} {
		if err := configure([]byte(raw)); err == nil {
			t.Fatalf("%q was accepted", raw)
		}
	}
}

func TestModelAvailabilityByEnterprise(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	useTestAuthDir(t, dir)
	personal := testAccount(t)
	team, other := personal, personal
	team.EnterpriseID, other.EnterpriseID = "one", "two"
	sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
	}}
	for _, c := range []credential{personal, team, other, team} {
		fetchListing(sender, c, mustSpec(t, c.Site), false)
	}
	if sender.count() != 3 {
		t.Errorf("got %d catalogue requests for three account contexts", sender.count())
	}
	denyModel(personal, "glm-5.3", "personal_free_user")
	denyModel(team, "other-model", "team")
	for _, phase := range []string{"in memory", "after reload"} {
		if !modelDenied(personal, "glm-5.3") || modelDenied(team, "glm-5.3") || !modelDenied(team, "other-model") || modelDenied(other, "other-model") || modelDenied(personal, "other-model") {
			t.Errorf("incorrect model denial scope %s", phase)
		}
		resetPluginState()
	}
	data, err := os.ReadFile(filepath.Join(dir, denialsFileName))
	var store denialStore
	if err != nil || json.Unmarshal(data, &store) != nil || store.Accounts[personal.Site+":"+personal.UID]["glm-5.3"].Until.IsZero() {
		t.Fatal("legacy personal denial key changed")
	}

	// Whitespace-only EnterpriseID must share the personal key; surrounding spaces must trim.
	spacedPersonal := personal
	spacedPersonal.EnterpriseID = "   "
	spacedTeam := team
	spacedTeam.EnterpriseID = " one "
	if listingKey(spacedPersonal) != listingKey(personal) || listingKey(spacedTeam) != listingKey(team) {
		t.Fatalf("listingKey did not trim EnterpriseID: %q vs %q, %q vs %q",
			listingKey(spacedPersonal), listingKey(personal), listingKey(spacedTeam), listingKey(team))
	}

	// Cold-start denyModel must load existing persisted denials before writing.
	resetPluginState()
	denyModel(other, "cold-model", "other")
	resetPluginState()
	if !modelDenied(personal, "glm-5.3") || !modelDenied(team, "other-model") || !modelDenied(other, "cold-model") {
		t.Fatal("cold-start denyModel overwrote existing persisted denials")
	}
}

func TestConcurrentDenyModelPreservesAllPersistedEntries(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())
	account := testAccount(t)
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			denyModel(account, fmt.Sprintf("model-%02d", i), "free")
		}(i)
	}
	close(start)
	wg.Wait()

	// Reload from disk into clean memory and ensure no concurrent save lost an entry.
	resetPluginState()
	for i := range workers {
		model := fmt.Sprintf("model-%02d", i)
		if !modelDenied(account, model) {
			t.Fatalf("persisted denial missing after concurrent saves: %s", model)
		}
	}
}

func TestARefusalOutlivesTheProcess(t *testing.T) {
	resetPluginState()
	dir := t.TempDir()
	useTestAuthDir(t, dir)
	one := credential{Site: siteWorkBuddyAI, UID: "user-1"}
	denyModel(one, "gpt-6-luna", "personal_free_user")
	if !modelDenied(one, "gpt-6-luna") {
		t.Fatal("the refusal was not recorded")
	}
	// Forget everything the process holds, as a restart would. The next question
	// is answered from the document, not from memory.
	if _, err := os.Stat(filepath.Join(dir, denialsFileName)); err != nil {
		t.Fatalf("the refusal was not written: %v", err)
	}
	denialMu.Lock()
	denials = map[string]map[string]modelDenial{}
	denialsLoaded = false
	denialMu.Unlock()
	if !modelDenied(one, "gpt-6-luna") {
		t.Fatal("the refusal was not read back from disk")
	}
	// A different account is not affected by another's refusal.
	if modelDenied(credential{Site: siteWorkBuddyAI, UID: "user-2"}, "gpt-6-luna") {
		t.Fatal("one account's refusal hid another account's model")
	}
	// A lapsed record is not read back either.
	denialMu.Lock()
	for account, models := range denials {
		for model, record := range models {
			record.until = time.Now().Add(-time.Minute)
			models[model] = record
		}
		denials[account] = models
	}
	denialMu.Unlock()
	saveDenials()
	denialMu.Lock()
	denials = map[string]map[string]modelDenial{}
	denialsLoaded = false
	denialMu.Unlock()
	if modelDenied(one, "gpt-6-luna") {
		t.Fatal("a lapsed refusal was read back")
	}
}

func TestDenialsNeverCreateJSONFilesInAuthDir(t *testing.T) {
	if strings.HasSuffix(strings.ToLower(denialsFileName), ".json") {
		t.Fatalf("denialsFileName %q must not end in .json", denialsFileName)
	}
	resetPluginState()
	dir := t.TempDir()
	useTestAuthDir(t, dir)

	one := credential{Site: siteWorkBuddyAI, UID: "user-1"}
	denyModel(one, "gpt-6-luna", "personal_free_user")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	foundState := false
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(strings.ToLower(name), ".json") {
			t.Fatalf("denials persistence created a .json file in auth dir: %s", name)
		}
		if name == denialsFileName {
			foundState = true
		}
	}
	if !foundState {
		t.Fatalf("expected %s in auth dir", denialsFileName)
	}
}

func TestLegacyDenialsFileMigratesAndCleansUp(t *testing.T) {
	one := credential{Site: siteWorkBuddyAI, UID: "user-1"}
	accountKey := listingKey(one)

	t.Run("active legacy entries migrate to state file and delete legacy json", func(t *testing.T) {
		resetPluginState()
		dir := t.TempDir()
		useTestAuthDir(t, dir)

		until := time.Now().Add(6 * time.Hour).UTC().Truncate(time.Second)
		legacy := denialStore{
			Accounts: map[string]map[string]denialRecord{
				accountKey: {
					"gpt-6-luna": {Until: until, UserType: "personal_free_user"},
				},
			},
		}
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		legacyPath := filepath.Join(dir, legacyDenialsFileName)
		if err := os.WriteFile(legacyPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		if !modelDenied(one, "gpt-6-luna") {
			t.Fatal("legacy denial was not loaded")
		}
		if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
			t.Fatalf("legacy %s still exists after migration (err=%v)", legacyDenialsFileName, err)
		}
		if _, err := os.Stat(filepath.Join(dir, denialsFileName)); err != nil {
			t.Fatalf("migrated %s missing: %v", denialsFileName, err)
		}

		// Clean reload must still see the migrated denial from the new state file.
		resetPluginState()
		if !modelDenied(one, "gpt-6-luna") {
			t.Fatal("migrated denial did not survive reload")
		}
	})

	t.Run("expired legacy file is deleted without creating state file", func(t *testing.T) {
		resetPluginState()
		dir := t.TempDir()
		useTestAuthDir(t, dir)

		legacy := denialStore{
			Accounts: map[string]map[string]denialRecord{
				accountKey: {
					"gpt-6-luna": {Until: time.Now().Add(-time.Minute), UserType: "personal_free_user"},
				},
			},
		}
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		legacyPath := filepath.Join(dir, legacyDenialsFileName)
		if err := os.WriteFile(legacyPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		if modelDenied(one, "gpt-6-luna") {
			t.Fatal("expired legacy denial should not be active")
		}
		if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
			t.Fatalf("expired legacy %s was not removed (err=%v)", legacyDenialsFileName, err)
		}
		if _, err := os.Stat(filepath.Join(dir, denialsFileName)); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s created for expired-only legacy file (err=%v)", denialsFileName, err)
		}
	})

	t.Run("corrupt legacy file is deleted without error", func(t *testing.T) {
		resetPluginState()
		dir := t.TempDir()
		useTestAuthDir(t, dir)

		legacyPath := filepath.Join(dir, legacyDenialsFileName)
		if err := os.WriteFile(legacyPath, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}

		if modelDenied(one, "gpt-6-luna") {
			t.Fatal("corrupt legacy file should not report denied")
		}
		if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
			t.Fatalf("corrupt legacy %s was not removed (err=%v)", legacyDenialsFileName, err)
		}
	})

	t.Run("both state and legacy files merge keeping longer expiry", func(t *testing.T) {
		resetPluginState()
		dir := t.TempDir()
		useTestAuthDir(t, dir)

		shortUntil := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
		longUntil := time.Now().Add(10 * time.Hour).UTC().Truncate(time.Second)

		stateDoc := denialStore{
			Accounts: map[string]map[string]denialRecord{
				accountKey: {
					"model-a": {Until: longUntil, UserType: "free"},
					"model-b": {Until: shortUntil, UserType: "free"},
				},
			},
		}
		legacyDoc := denialStore{
			Accounts: map[string]map[string]denialRecord{
				accountKey: {
					"model-a": {Until: shortUntil, UserType: "free"},
					"model-b": {Until: longUntil, UserType: "free"},
					"model-c": {Until: longUntil, UserType: "free"},
				},
			},
		}
		stateRaw, _ := json.Marshal(stateDoc)
		legacyRaw, _ := json.Marshal(legacyDoc)
		if err := os.WriteFile(filepath.Join(dir, denialsFileName), stateRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		legacyPath := filepath.Join(dir, legacyDenialsFileName)
		if err := os.WriteFile(legacyPath, legacyRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		if !modelDenied(one, "model-a") || !modelDenied(one, "model-b") || !modelDenied(one, "model-c") {
			t.Fatal("merged denials missing expected models")
		}
		if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
			t.Fatalf("legacy %s still exists after merge (err=%v)", legacyDenialsFileName, err)
		}
		persistedRaw, err := os.ReadFile(filepath.Join(dir, denialsFileName))
		if err != nil {
			t.Fatal(err)
		}
		var persisted denialStore
		if err := json.Unmarshal(persistedRaw, &persisted); err != nil {
			t.Fatal(err)
		}
		for _, model := range []string{"model-a", "model-b", "model-c"} {
			if got := persisted.Accounts[accountKey][model].Until; !got.Equal(longUntil) {
				t.Fatalf("%s until = %v, want %v", model, got, longUntil)
			}
		}
	})

	t.Run("saveDenials removes leftover legacy json", func(t *testing.T) {
		resetPluginState()
		dir := t.TempDir()
		useTestAuthDir(t, dir)

		// Mark already loaded, then drop a stale legacy file to verify saveDenials cleans it up.
		_ = modelDenied(one, "model-x")
		legacyPath := filepath.Join(dir, legacyDenialsFileName)
		if err := os.WriteFile(legacyPath, []byte(`{"accounts":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		denyModel(one, "model-x", "free")
		if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
			t.Fatalf("saveDenials left legacy %s behind (err=%v)", legacyDenialsFileName, err)
		}
	})
}

func TestOfflineModelCannotReturnViaFallback(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, modelsPath) {
			return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3","auto"]}],"models":[{"id":"glm-5.3"},{"id":"auto"}]}}`), nil
		}
		return jsonReply(400, `{"code":11166,"msg":"model is offline"}`), nil
	}}
	req := pluginapi.ExecutorRequest{StorageJSON: testCredential(siteWorkBuddy), Model: "glm-5.3", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}
	for i := 0; i < 2; i++ {
		_, err := execute(req, sender)
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.Code != "unknown_model" {
			t.Errorf("attempt %d: %v", i, err)
		}
	}
	if sender.count() != 2 {
		t.Fatalf("want one config read and one chat, got %d", sender.count())
	}
	out, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: req.StorageJSON}, sender)
	if err != nil || len(out.Models) != 1 || out.Models[0].ID != "auto" {
		t.Fatalf("offline model still advertised: %v %v", out, err)
	}
}

func TestAModelThePlanRefusesIsHiddenAndNotRetried(t *testing.T) {
	resetPluginState()
	chats := 0
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.HasSuffix(req.URL, "/v3/config"):
			return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["gpt-6.1-sol","gpt-5.5"]}],"models":[{"id":"gpt-6.1-sol"},{"id":"gpt-5.5"}]}}`), nil
		default:
			chats++
			return jsonReply(400, `{"code":400,"msg":"model [gpt-6.1-sol] is not allowed for user type [personal_free_user]"}`), nil
		}
	}}
	body, _ := json.Marshal(map[string]any{"model": "gpt-6.1-sol", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	storage := testCredential(siteWorkBuddyAI)
	_, err := execute(pluginapi.ExecutorRequest{Model: "gpt-6.1-sol", Payload: body, StorageJSON: storage}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusBadRequest || perr.Code != "unknown_model" {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(perr.Message, "gpt-6.1-sol") || !strings.Contains(perr.Message, "personal_free_user") {
		t.Fatalf("message = %q", perr.Message)
	}
	models, err := modelsForAuth(pluginapi.AuthModelRequest{StorageJSON: storage}, sender)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range models.Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "gpt-5.5" {
		t.Fatalf("models = %v", ids)
	}
	_, err = execute(pluginapi.ExecutorRequest{Model: "gpt-6.1-sol", Payload: body, StorageJSON: storage}, sender)
	if !errors.As(err, &perr) || perr.Code != "unknown_model" {
		t.Fatalf("second err = %#v", err)
	}
	if chats != 1 {
		t.Fatalf("the refused model was sent %d times", chats)
	}
}

func TestAPlanRefusalUsesTheModelSupportCode(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		switch {
		case strings.HasSuffix(req.URL, "/v3/config"):
			return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["gemini-3.8-flash"]}],"models":[{"id":"gemini-3.8-flash"}]}}`), nil
		default:
			return jsonReply(400, `{"code":400,"msg":"model [gemini-3.8-flash] is not allowed for user type [personal_free_user]"}`), nil
		}
	}}
	body, _ := json.Marshal(map[string]any{"model": "gemini-3.8-flash", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := execute(pluginapi.ExecutorRequest{Model: "gemini-3.8-flash", Payload: body, StorageJSON: testCredential(siteWorkBuddyAI)}, sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("err = %#v", err)
	}
	// The code is the routing contract: CPA reads "unknown_model" as this
	// credential not having the model and asks another provider of it, whatever
	// the message says. The message is for the person reading it.
	if perr.Code != "unknown_model" {
		t.Fatalf("code = %q", perr.Code)
	}
	if !strings.Contains(perr.Message, "not available for your plan") {
		t.Fatalf("message = %q", perr.Message)
	}
}

// TestAMidStreamRefusalClosesWithItsStatus locks the host bridge's error_detail
// contract: a refusal that ends an already-answered stream has to reach the
// host's routing with its own status, or the host answers every mid-stream
// refusal as a statusless 500 and no cooldown or rotation follows.
func TestAMidStreamRefusalClosesWithItsStatus(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
	}}
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	// Hold the first read until executeStream has returned the client headers.
	previous := firstFrameWindow
	firstFrameWindow = 0
	releaseRead := make(chan struct{})
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	readStreamChunk = func(string) (hostReadResponse, error) {
		<-releaseRead
		return hostReadResponse{Payload: []byte("data: {\"code\":11128,\"msg\":\"Illegal API invocation from an unapproved channel\"}\n\n"), Done: true}, nil
	}

	closed := make(chan *pluginabi.Error, 1)
	closeHostStreamWith = func(id, message string, err error) {
		var detail *pluginabi.Error
		errors.As(err, &detail)
		closed <- detail
	}
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		firstFrameWindow = previous
		pumpFinished = nil
		closeHostStreamWith = closeStreamWithError
	}()
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	out, err := executeStream(pluginapi.ExecutorRequest{Model: "glm-5.3", Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "stream-out", sender)
	close(releaseRead)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("stream pump did not finish")
	}
	if err != nil || out["headers"] == nil {
		t.Fatalf("out = %v, err = %#v", out, err)
	}
	select {
	case detail := <-closed:
		if detail == nil {
			t.Fatal("the stream was closed without an error_detail")
		}
		if detail.HTTPStatus != http.StatusForbidden || detail.Code != "forbidden" {
			t.Fatalf("detail = %d %s", detail.HTTPStatus, detail.Code)
		}
	default:
		t.Fatal("the stream was never closed")
	}
}

func TestACanceledRequestIsTheCallersNotTheCredentials(t *testing.T) {
	resetPluginState()
	cases := []struct {
		cause    string
		status   int
		code     string
		contains string
	}{
		{"context canceled", 499, "client_closed", "caller closed the request"},
		{"Post \"https://copilot.tencent.com/v2/chat/completions\": context deadline exceeded", http.StatusGatewayTimeout, "upstream_timeout", "time limit"},
		{"write tcp 10.0.0.1:1234->1.2.3.4:443: write: broken pipe", 499, "client_closed", "caller closed"},
		{"upstream connect error", 503, "transport_error", "transport failed"},
	}
	for _, tc := range cases {
		sender := &fakeSender{reply: func(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			return pluginapi.HTTPResponse{}, &transportError{cause: tc.cause}
		}}
		// The model list has to answer, or the request would stop before the chat.
		listing := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
			if strings.HasSuffix(req.URL, "/v3/config") {
				return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
			}
			return sender.reply(req)
		}}
		body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
		_, err := execute(pluginapi.ExecutorRequest{Model: "glm-5.3", Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, listing)
		var perr *pluginabi.Error
		if !errors.As(err, &perr) {
			t.Fatalf("%q: err = %#v", tc.cause, err)
		}
		if perr.HTTPStatus != tc.status || perr.Code != tc.code {
			t.Fatalf("%q: %d %s", tc.cause, perr.HTTPStatus, perr.Code)
		}
		if !strings.Contains(perr.Message, tc.contains) {
			t.Fatalf("%q: message %q", tc.cause, perr.Message)
		}
	}
}

func TestExecuteStreamAnswersBeforeAThinkingModel(t *testing.T) {
	resetPluginState()
	previous := firstFrameWindow
	firstFrameWindow = 40 * time.Millisecond
	defer func() { firstFrameWindow = previous }()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
	}}
	think := make(chan struct{})
	first := true
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	readStreamChunk = func(string) (hostReadResponse, error) {
		<-think
		if first {
			first = false
			return hostReadResponse{Payload: []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"late\"}}]}\n\n"), Done: true}, nil
		}
		return hostReadResponse{Done: true}, nil
	}
	emitted := make(chan string, 4)
	emitStreamFrame = func(_ string, payload []byte, _ []usageMeasurement) error { emitted <- string(payload); return nil }
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	at := time.Now()
	if _, err := executeStream(pluginapi.ExecutorRequest{Model: "glm-5.3", Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "stream-out", sender); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(at); waited > firstFrameWindow*5 {
		t.Fatalf("the client was held %v while the model thought", waited)
	}
	close(think)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream never finished")
	}
	select {
	case frame := <-emitted:
		if !strings.Contains(frame, "late") {
			t.Fatalf("frame = %q", frame)
		}
	default:
		t.Fatal("the late frame was never delivered")
	}
}

func TestExecuteStreamReportsACanceledCaller(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["glm-5.3"]}],"models":[{"id":"glm-5.3"}]}}`), nil
	}}
	openHTTPStream = func(plan requestPlan, callbackID string) (hostStreamResponse, error) {
		return hostStreamResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}, StreamID: "stream-1"}, nil
	}
	readStreamChunk = func(string) (hostReadResponse, error) {
		return hostReadResponse{}, &transportError{cause: "context canceled"}
	}
	emitStreamFrame = func(string, []byte, []usageMeasurement) error { return nil }
	finished := make(chan struct{})
	pumpFinished = func(string) { close(finished) }
	defer func() {
		openHTTPStream = openUpstreamStream
		readStreamChunk = readHostStream
		emitStreamFrame = emitStreamChunk
		pumpFinished = nil
	}()
	body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "messages": []map[string]any{{"role": "user", "content": "hi"}}})
	_, err := executeStream(pluginapi.ExecutorRequest{Model: "glm-5.3", Payload: body, StorageJSON: testCredential(siteWorkBuddy)}, "cb", "stream-out", sender)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != 499 || perr.Code != "client_closed" {
		t.Fatalf("err = %#v", err)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the pump never returned")
	}
}

func TestCountTokensIsNotInvented(t *testing.T) {
	_, err := countTokens()
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusNotImplemented {
		t.Fatalf("err = %#v", err)
	}
}

func startTestLogin(t *testing.T, dir, site string) pluginapi.AuthLoginStartResponse {
	t.Helper()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if !strings.Contains(req.URL, "platform="+site) {
			t.Fatalf("start URL = %s", req.URL)
		}
		return jsonReply(200, `{"code":0,"data":{"state":"vendor-state","authUrl":"https://example.test/login"}}`), nil
	}}
	start, err := startLogin(pluginapi.AuthLoginStartRequest{Provider: site, Host: pluginapi.HostConfigSummary{AuthDir: dir}}, sender)
	if err != nil {
		t.Fatal(err)
	}
	return start
}

func mustNonce(t *testing.T, dir, state string) []byte {
	t.Helper()
	key, err := loadStateKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openState(key, state)
	if err != nil {
		t.Fatal(err)
	}
	return opened.Nonce
}

func mustSpec(t *testing.T, id string) siteSpec {
	t.Helper()
	spec, ok := siteFor(id)
	if !ok {
		t.Fatalf("no site %q", id)
	}
	return spec
}

func bytesJoin(parts [][]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
