package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const nativeSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5.5","role":"assistant","usage":{"input_tokens":9}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2,"credit":0.03}}

event: message_stop
data: {"type":"message_stop"}

`

func TestNativeMessagesExecution(t *testing.T) {
	resetPluginState()
	sender := &fakeSender{reply: func(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
		if strings.HasSuffix(req.URL, modelsPath) {
			return jsonReply(200, `{"code":0,"data":{"agents":[{"name":"cli","models":["claude-opus-5.5"]}],"models":[{"id":"claude-opus-5.5"}]}}`), nil
		}
		return pluginapi.HTTPResponse{StatusCode: 200, Body: []byte(nativeSSE)}, nil
	}}
	req := pluginapi.ExecutorRequest{StorageJSON: testCredential(siteWorkBuddy), Model: "claude-opus-5.5", Payload: []byte(`{"max_completion_tokens":100,"messages":[{"role":"system","content":"Be concise"},{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)}
	out, err := execute(req, sender)
	if err != nil {
		t.Fatal(err)
	}
	sent := sender.last()
	var body map[string]any
	_ = json.Unmarshal(sent.Body, &body)
	if !strings.HasSuffix(sent.URL, "/v1/messages") || body["stream"] != true || body["max_tokens"] != float64(100) || body["stream_options"] != nil || body["system"] == nil || !strings.Contains(string(sent.Body), `"input_schema"`) {
		t.Fatalf("native payload: %s", sent.Body)
	}
	if !strings.Contains(string(out.Payload), `"content":"Hello"`) || !strings.Contains(string(out.Payload), `"prompt_tokens":9`) || len(out.UsageMeasurements) != 1 || *out.UsageMeasurements[0].Value != 0.03 {
		t.Fatalf("reply: %s, measurements: %v", out.Payload, out.UsageMeasurements)
	}
	req.StorageJSON = testCredential(siteWorkBuddyAI)
	plan, err := prepareRequest(req, sender)
	if err != nil || !strings.HasSuffix(plan.HTTP.URL, chatPath) {
		t.Fatalf("AI route %s, %v", plan.HTTP.URL, err)
	}
}

func TestMessagesThinkingLimits(t *testing.T) {
	for _, tc := range []struct {
		limit      int
		effort     string
		choice     any
		wantChoice string
		wantBudget int
	}{
		{4096, "high", "auto", "auto", 4095},
		{32000, "high", "auto", "auto", 24576},
		{1024, "high", "auto", "auto", 0},
		{4096, "minimal", "auto", "auto", 0},
		{4096, "high", "required", "any", 0},
		{4096, "high", map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}, "tool", 0},
	} {
		body, err := messagesRequest("claude-opus-5.5", mustJSON(t, map[string]any{
			"messages":              []any{map[string]any{"role": "user", "content": "hi"}},
			"tools":                 []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}}},
			"reasoning_effort":      tc.effort,
			"max_completion_tokens": tc.limit,
			"tool_choice":           tc.choice,
		}))
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Limit    int                   `json:"max_tokens"`
			Choice   struct{ Type string } `json:"tool_choice"`
			Thinking *struct {
				Budget int `json:"budget_tokens"`
			}
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got.Limit != tc.limit || got.Choice.Type != tc.wantChoice || (tc.wantBudget == 0) != (got.Thinking == nil) || (got.Thinking != nil && got.Thinking.Budget != tc.wantBudget) {
			t.Errorf("limit=%d choice=%s: %s", tc.limit, tc.wantChoice, body)
		}
	}
}

func TestMessagesFilteredCompletion(t *testing.T) {
	start := strings.SplitN(nativeSSE, "event: content_block_start", 2)[0]
	for _, reason := range []string{"refusal", "sensitive"} {
		body := start + `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"` + reason + `"},"usage":{"output_tokens":0}}

event: message_stop
data: {"type":"message_stop"}

`
		r := upstreamResponse{status: 200, bridge: &messagesBridge{model: "claude-opus-5.5"}}
		out, _, err := r.aggregateStream([]byte(body))
		if err != nil || !strings.Contains(string(out), `"finish_reason":"content_filter"`) || !strings.Contains(string(out), `"content":null`) {
			t.Errorf("%s: %s, %v", reason, out, err)
		}
	}
}

func TestMessagesStandaloneCredits(t *testing.T) {
	old := emitStreamFrame
	defer func() { emitStreamFrame = old }()
	var records []usageMeasurement
	emitStreamFrame = func(_ string, payload []byte, m []usageMeasurement) error {
		if len(m) > 0 && len(payload) > 0 {
			t.Error("unexpected client event for standalone credits")
		}
		records = append(records, m...)
		return nil
	}
	events := strings.Replace(nativeSSE, `,"credit":0.03`, "", 1) + `data: {"type":"usage","usage":{"credit":0.03}}

`
	p := streamPump{reply: upstreamResponse{status: 200, bridge: &messagesBridge{model: "claude-opus-5.5"}}}
	if !p.deliver(p.buffer.push([]byte(events))) || len(records) != 1 || records[0].Name != "credits" || *records[0].Value != 0.03 {
		t.Fatalf("standalone usage not reported exactly once: %v", records)
	}
}

func TestNativeMessagesStreamToolAndRefusal(t *testing.T) {
	const events = `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tool_1","name":"lookup","input":{}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"n\":2}"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"error","error":{"internal_code":11159,"message":"invalid signature"}}

`
	var emitted []string
	var detail *pluginabi.Error
	emitStreamFrame = func(_ string, payload []byte, _ []usageMeasurement) error {
		emitted = append(emitted, string(payload))
		return nil
	}
	closeHostStreamWith = func(_, _ string, err error) { errors.As(err, &detail) }
	defer func() { emitStreamFrame = emitStreamChunk; closeHostStreamWith = closeStreamWithError }()
	p := streamPump{reply: upstreamResponse{credential: testAccount(t), status: 200, bridge: &messagesBridge{model: "claude-opus-5.5"}}}
	start := strings.SplitN(nativeSSE, "event: content_block_start", 2)[0]
	if !p.deliver(p.buffer.push([]byte(start))) || p.deliver(p.buffer.push([]byte(events))) {
		t.Fatal("unexpected stream termination")
	}
	if len(emitted) != 2 || !strings.Contains(emitted[1], `"name":"lookup"`) || !strings.Contains(emitted[1], `"arguments":"{\"n\":2}"`) || detail == nil || !detail.IsRequestScoped() || detail.HTTPStatus != 400 {
		t.Fatalf("emitted=%v error=%v", emitted, detail)
	}
}
