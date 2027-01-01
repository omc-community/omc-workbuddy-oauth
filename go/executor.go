package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type credentialGate struct {
	cond   *sync.Cond
	active int
}

var gateMu sync.Mutex
var gates = map[string]*credentialGate{}

// acquire bounds simultaneous requests per credential, as WorkBuddy's plans
// expect.
func acquire(id string) func() {
	gateMu.Lock()
	g := gates[id]
	if g == nil {
		g = &credentialGate{cond: sync.NewCond(&gateMu)}
		gates[id] = g
	}
	for g.active >= getConfig().MaxConcurrency {
		g.cond.Wait()
	}
	g.active++
	gateMu.Unlock()
	return func() { gateMu.Lock(); g.active--; g.cond.Broadcast(); gateMu.Unlock() }
}

type requestPlan struct {
	AuthID             string
	HTTP               pluginapi.HTTPRequest
	Model              string
	Credential         credential
	Spec               siteSpec
	Session            string
	Chat               map[string]any
	PromptKey          string
	CommaTouchedSystem bool
}

func (plan requestPlan) buildHTTP(chat map[string]any) (pluginapi.HTTPRequest, error) {
	body, err := json.Marshal(chat)
	if err != nil {
		return pluginapi.HTTPRequest{}, pluginabi.NewError("invalid_request", "invalid chat completion request", 400)
	}
	headers := http.Header{}
	signHeaders(plan.Spec, plan.Credential, headers)
	chatHeaders(plan.Spec, plan.Model, headers)
	messages, _ := chat["messages"].([]any)
	attend(headers, messages, plan.Session, plan.Credential)
	headers.Set("Content-Type", "application/json")
	return pluginapi.HTTPRequest{Method: "POST", URL: plan.Spec.Endpoint + chatPath, Headers: headers, Body: body}, nil
}

// nextChannelRescue builds the next same-credential request shape after a
// WorkBuddy 11128 channel-check refusal: first inserting a comma into generic
// agent openers in system/assistant messages, then moving custom system
// instructions into the first user message. It returns false once no stronger
// rewrite applies so a refused request never loops.
func (plan requestPlan) nextChannelRescue(current rescueMode) (requestPlan, rescueMode, bool) {
	if plan.Chat == nil {
		return requestPlan{}, current, false
	}
	if current < rescueComma {
		candidate := cloneMap(plan.Chat)
		if changed, touchedSystem := commaPaused(candidate); changed {
			httpReq, err := plan.buildHTTP(candidate)
			if err == nil {
				next := plan
				next.Chat = candidate
				next.HTTP = httpReq
				next.CommaTouchedSystem = touchedSystem
				return next, rescueComma, true
			}
		}
	}
	if current < rescueMove {
		candidate := cloneMap(plan.Chat)
		if systemAsUser(candidate) {
			httpReq, err := plan.buildHTTP(candidate)
			if err == nil {
				next := plan
				next.Chat = candidate
				next.HTTP = httpReq
				next.CommaTouchedSystem = false
				return next, rescueMove, true
			}
		}
	}
	return requestPlan{}, current, false
}

// prepareRequest turns an OpenAI chat completion into a signed WorkBuddy request.
func prepareRequest(req pluginapi.ExecutorRequest, sender httpSender) (requestPlan, rescueMode, error) {
	var plan requestPlan
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return plan, rescueNone, pluginabi.NewError("invalid_auth", "invalid WorkBuddy credential", 401)
	}
	spec, ok := configuredSpec(c.Site)
	if !ok {
		return plan, rescueNone, pluginabi.NewError("invalid_auth", "invalid WorkBuddy credential", 401)
	}
	model := trimModelPrefix(strings.TrimSpace(req.Model))
	if model == "" {
		return plan, rescueNone, pluginabi.NewError("invalid_request", "model is required", 400)
	}
	chat, err := parseChat(req.Payload)
	if err != nil {
		return plan, rescueNone, pluginabi.NewError("invalid_request", err.Error(), 400)
	}
	m, ok := findModel(sender, c, spec, model)
	if !ok {
		return plan, rescueNone, pluginabi.NewError("unknown_model", fmt.Sprintf("unknown WorkBuddy model %q", model), 400)
	}
	normalizeChat(chat, m)
	// WorkBuddy refuses a chat it cannot stream, so every request is streamed
	// upstream; ask for the usage chunk on every stream so both buffered
	// aggregation and the host's streaming translators and usage accounting see it.
	chat["stream"] = true
	options, _ := chat["stream_options"].(map[string]any)
	if options == nil {
		options = map[string]any{}
	}
	options["include_usage"] = true
	chat["stream_options"] = options
	chat["model"] = m.Key

	promptKey := systemPromptKey(c.Site, chat)
	initialMode := rescueNone
	switch lookupPromptRescue(promptKey) {
	case rescueMove:
		if systemAsUser(chat) {
			initialMode = rescueMove
		}
	case rescueComma:
		if changed, _ := commaPaused(chat); changed {
			initialMode = rescueComma
		}
	}

	plan = requestPlan{
		AuthID:     strings.TrimSpace(req.AuthID),
		Model:      m.Key,
		Credential: c,
		Spec:       spec,
		Session:    sessionOf(req.Headers),
		Chat:       chat,
		PromptKey:  promptKey,
	}
	httpReq, err := plan.buildHTTP(chat)
	if err != nil {
		return plan, rescueNone, err
	}
	plan.HTTP = httpReq
	return plan, initialMode, nil
}

func (plan requestPlan) rememberRescue(mode rescueMode) {
	if mode == rescueMove {
		rememberPromptRescue(plan.PromptKey, rescueMove)
	} else if mode == rescueComma && plan.CommaTouchedSystem {
		rememberPromptRescue(plan.PromptKey, rescueComma)
	}
}

func (plan requestPlan) response(status int, headers http.Header) upstreamResponse {
	return upstreamResponse{
		authID: plan.AuthID, credential: plan.Credential, model: plan.Model,
		status: status, headers: headers,
	}
}

type executorResponse struct {
	pluginapi.ExecutorResponse
	UsageMeasurements []usageMeasurement `json:"usage_measurements,omitempty"`
}

// execute answers one non-streaming chat completion. WorkBuddy always streams, so
// the buffered body is read as SSE either way.
func execute(req pluginapi.ExecutorRequest, sender httpSender) (executorResponse, error) {
	plan, rescueStage, err := prepareRequest(req, sender)
	if err != nil {
		return executorResponse{}, err
	}
	release := acquire(req.AuthID)
	defer release()
	for {
		resp, err := sender.Do(plan.HTTP)
		if err != nil {
			return executorResponse{}, transportFailure(err)
		}
		reply := plan.response(resp.StatusCode, resp.Headers)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if isChannelCheckBody(resp.Body) {
				if nextPlan, nextMode, ok := plan.nextChannelRescue(rescueStage); ok {
					plan, rescueStage = nextPlan, nextMode
					continue
				}
			}
			return executorResponse{}, reply.httpFailure(resp.Body)
		}
		payload, credits, channelCheck, err := reply.aggregateStream(resp.Body)
		if err != nil {
			if channelCheck {
				if nextPlan, nextMode, ok := plan.nextChannelRescue(rescueStage); ok {
					plan, rescueStage = nextPlan, nextMode
					continue
				}
			}
			return executorResponse{}, err
		}
		plan.rememberRescue(rescueStage)
		recordModelSuccess(plan.AuthID, plan.Model, plan.Credential.Site, cooldownNow())
		return executorResponse{
			ExecutorResponse: pluginapi.ExecutorResponse{
				Payload: payload,
				Headers: http.Header{"Content-Type": {"application/json"}},
				Metadata: map[string]any{
					"upstream_host":  plan.Credential.Site,
					"upstream_model": plan.Model,
				},
			},
			UsageMeasurements: creditMeasurements(credits),
		}, nil
	}
}

type hostStreamResponse struct {
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers"`
	StreamID   string      `json:"stream_id"`
}

type hostReadResponse struct {
	Payload []byte `json:"payload"`
	Error   string `json:"error"`
	Done    bool   `json:"done"`
}

func readHostStream(id string) (hostReadResponse, error) {
	var r hostReadResponse
	if err := hostRPC("host.http.stream_read", map[string]any{"stream_id": id}, &r); err != nil {
		return r, &transportError{cause: err.Error()}
	}
	if r.Error != "" {
		return r, &transportError{cause: r.Error}
	}
	return r, nil
}

func closeHostStream(id string) {
	_ = hostRPC("host.http.stream_close", map[string]any{"stream_id": id}, nil)
}

func emitStreamChunk(id string, payload []byte, measurements []usageMeasurement) error {
	return hostRPC("host.stream.emit", struct {
		StreamID          string             `json:"stream_id"`
		Payload           []byte             `json:"payload,omitempty"`
		UsageMeasurements []usageMeasurement `json:"usage_measurements,omitempty"`
	}{id, payload, measurements}, nil)
}

func closeStream(id, message string) {
	_ = hostRPC("host.stream.close", map[string]any{"stream_id": id, "error": message}, nil)
}

// closeStreamWithError ends a stream with the structured error the host's router
// reads: without error_detail the host sees a statusless plugin failure and
// answers every mid-stream refusal as a 500, so a 403 entitlement or a 429 rate
// limit never reaches the routing and cooldown decisions. An error that carries
// no pluginabi.Error is closed without one.
func closeStreamWithError(id, message string, err error) {
	var detail *pluginabi.Error
	_ = errors.As(err, &detail)
	if detail == nil {
		closeStream(id, message)
		return
	}
	_ = hostRPC("host.stream.close", map[string]any{"stream_id": id, "error": message, "error_detail": detail}, nil)
}

// readWholeStream drains and closes a host HTTP stream, with a bound so a
// misbehaving upstream cannot exhaust memory.
func readWholeStream(id string) ([]byte, error) {
	defer closeHostStream(id)
	var out []byte
	for {
		r, err := readStreamChunk(id)
		if err != nil {
			return nil, err
		}
		out = append(out, r.Payload...)
		if len(out) > 1<<20 {
			return nil, errors.New("upstream error body too large")
		}
		if r.Done {
			return out, nil
		}
	}
}

// Streaming seams. Tests replace them to exercise the pump without a plugin host.
var (
	readStreamChunk     = readHostStream
	emitStreamFrame     = emitStreamChunk
	openHTTPStream      = openUpstreamStream
	closeHostStreamWith = closeStreamWithError
	// pumpFinished is nil in production; a test sets it to learn that a pump has
	// returned before it puts the seams above back.
	pumpFinished func(source string)
)

func openUpstreamStream(plan requestPlan, callbackID string) (hostStreamResponse, error) {
	var response hostStreamResponse
	err := hostRPC("host.http.do_stream", map[string]any{"host_callback_id": callbackID, "request": plan.HTTP}, &response)
	return response, err
}

// streamPump copies one WorkBuddy event stream into the host stream. Each
// frame is forwarded as a complete "data: <json>\n\n" SSE event: cross-format
// translators (such as OpenAI -> Anthropic) drop payloads without a "data:"
// prefix, while same-format OpenAI streams pass through the host's SSE
// deframer. An event with no data (a comment, a keep-alive) is not forwarded.
type streamPump struct {
	source, target string
	buffer         sseBuffer
	reply          upstreamResponse
	done           bool
	seenEvent       bool
	jsonBody        []byte
	channelCheck    bool
	successRecorded bool
}

func (p *streamPump) markSuccess() {
	if p.successRecorded {
		return
	}
	p.successRecorded = true
	recordModelSuccess(p.reply.authID, p.reply.model, p.reply.credential.Site, cooldownNow())
}

// firstFrameWindow is how long a streaming request waits for WorkBuddy's first
// event before it answers the client. WorkBuddy sends nothing while a reasoning
// model thinks, so waiting for the first event before replying held the client's
// headers — and every byte — for as long as the model thought; a caller, or a
// proxy along the way, then gave up. That is the HTTP 499 with "context canceled"
// a live streaming deepseek-v4.1-flash-sg request showed. Two seconds still
// catches a refusal WorkBuddy writes as the stream's first event.
var firstFrameWindow = 2 * time.Second

func (p *streamPump) read() ([]sseFrame, error) {
	chunk, err := readStreamChunk(p.source)
	if err != nil {
		return nil, transportFailure(err)
	}
	p.done = chunk.Done
	// Some 200 refusals carry a JSON body despite missing or SSE headers.
	// Keep only a JSON candidate, never a second copy of a normal stream.
	if !p.seenEvent && len(p.buffer.buf) == 0 {
		trimmed := bytes.TrimSpace(chunk.Payload)
		if len(trimmed) == 0 && !p.done && p.jsonBody == nil {
			return nil, nil
		}
		if p.jsonBody != nil || bytes.HasPrefix(trimmed, []byte("{")) {
			if len(p.jsonBody)+len(chunk.Payload) > 1<<20 {
				return nil, pluginabi.NewError("upstream_error", "WorkBuddy error body too large", http.StatusBadGateway)
			}
			p.jsonBody = append(p.jsonBody, chunk.Payload...)
			if p.done {
				p.channelCheck = isChannelCheckBody(p.jsonBody)
				return nil, p.reply.httpFailure(p.jsonBody)
			}
			return nil, nil
		}
	}
	frames := p.buffer.push(chunk.Payload)
	if p.done {
		frames = append(frames, p.buffer.flush()...)
	}
	p.seenEvent = p.seenEvent || len(frames) > 0
	if p.done && !p.seenEvent {
		return nil, pluginabi.NewError("upstream_error", "WorkBuddy ended without an answer", http.StatusBadGateway)
	}
	return frames, nil
}

// Keep the first batch until CPA knows whether it can open the client stream.
func (p *streamPump) first() ([]sseFrame, error) {
	for attempt := 0; !p.done && (attempt < 8 || p.jsonBody != nil); attempt++ {
		frames, err := p.read()
		if err != nil {
			return nil, err
		}
		if len(frames) == 0 {
			continue
		}
		for _, frame := range frames {
			if frame.refusal != nil {
				p.channelCheck = frame.refusal.isChannelCheckRefusal()
				return nil, p.reply.classify(*frame.refusal)
			}
		}
		p.markSuccess()
		return frames, nil
	}
	return nil, nil
}

func (p *streamPump) deliver(frames []sseFrame) bool {
	for _, frame := range frames {
		if frame.refusal != nil {
			err := p.reply.classify(*frame.refusal)
			closeHostStreamWith(p.target, err.Error(), err)
			return false
		}
		p.markSuccess()
		measurements := creditMeasurements(frame.credits)
		if frame.measurementOnly {
			if len(measurements) > 0 && emitStreamFrame(p.target, nil, measurements) != nil {
				closeStream(p.target, "client stream closed")
				return false
			}
			continue
		}
		if emitStreamFrame(p.target, framedEvent(frame.Data), measurements) != nil {
			closeStream(p.target, "client stream closed")
			return false
		}
	}
	return true
}

// WorkBuddy uses an empty finish reason while generating and can attach an
// empty legacy call to a plain text answer. Strict chat clients interpret
// non-null values as a terminal reason or a function call, respectively.
func normalizeStreamPlaceholders(data []byte) []byte {
	if !bytes.Contains(data, []byte(`""`)) {
		return data
	}
	var chunk map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&chunk); err != nil || len(bytes.TrimSpace(data[dec.InputOffset():])) != 0 {
		return data
	}
	choices, _ := chunk["choices"].([]any)
	changed := false
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		if choice["finish_reason"] == "" {
			choice["finish_reason"] = nil
			changed = true
		}
		delta, _ := choice["delta"].(map[string]any)
		call, _ := delta["function_call"].(map[string]any)
		if len(call) == 2 && call["name"] == "" && call["arguments"] == "" {
			delta["function_call"] = nil
			changed = true
		}
	}
	if !changed {
		return data
	}
	normalized, err := json.Marshal(chunk)
	if err != nil {
		return data
	}
	return normalized
}

// framedEvent formats one upstream event as a single blank-line-terminated SSE
// data event so both cross-format translators and the host's same-format SSE
// deframer accept it.
func framedEvent(data []byte) []byte {
	data = normalizeStreamPlaceholders(data)
	out := make([]byte, 0, len(data)+8)
	out = append(out, "data: "...)
	out = append(out, data...)
	return append(out, '\n', '\n')
}

func (p *streamPump) run() {
	for !p.done {
		frames, err := p.read()
		if err != nil {
			closeHostStreamWith(p.target, err.Error(), err)
			return
		}
		if !p.deliver(frames) {
			return
		}
	}
	// CPA owns the terminal marker for the client's protocol.
	closeStream(p.target, "")
}

type firstResult struct {
	err          error
	channelCheck bool
}

// executeStream opens the upstream stream, rejects a refusal before any chunk
// reaches the client, and then pumps asynchronously.
func executeStream(req pluginapi.ExecutorRequest, callbackID, streamID string, sender httpSender) (map[string]any, error) {
	if streamID == "" {
		return nil, pluginabi.NewError("invalid_request", "stream ID required", 400)
	}
	plan, rescueStage, err := prepareRequest(req, sender)
	if err != nil {
		return nil, err
	}
	release := acquire(req.AuthID)
	for {
		response, err := openHTTPStream(plan, callbackID)
		if err != nil {
			release()
			return nil, transportFailure(err)
		}
		if response.StreamID == "" {
			release()
			return nil, pluginabi.NewError("transport_error", "WorkBuddy upstream stream unavailable", 503)
		}
		reply := plan.response(response.StatusCode, response.Headers)
		contentType := strings.ToLower(response.Headers.Get("Content-Type"))
		if response.StatusCode < 200 || response.StatusCode >= 300 || strings.Contains(contentType, "application/json") {
			raw, readErr := readWholeStream(response.StreamID)
			if readErr != nil {
				release()
				return nil, pluginabi.NewError("transport_error", "WorkBuddy upstream stream failed", 503)
			}
			if isChannelCheckBody(raw) {
				if nextPlan, nextMode, ok := plan.nextChannelRescue(rescueStage); ok {
					plan, rescueStage = nextPlan, nextMode
					continue
				}
			}
			release()
			return nil, reply.httpFailure(raw)
		}
		// Answer the client as soon as the stream is open. Reading until the answer
		// starts would keep the client waiting through a reasoning model's thinking,
		// and a refusal WorkBuddy writes as the stream's first event is still caught
		// inside firstFrameWindow.
		pump := &streamPump{source: response.StreamID, target: streamID, reply: reply}
		started := make(chan bool, 1)
		ready := make(chan firstResult, 1)
		done := make(chan struct{})
		attemptPlan, attemptStage := plan, rescueStage
		go func() {
			defer close(done)
			if pumpFinished != nil {
				defer pumpFinished(pump.source)
			}
			defer closeHostStream(pump.source)
			frames, err := pump.first()
			ready <- firstResult{err: err, channelCheck: pump.channelCheck}
			answered := <-started
			if !answered {
				return
			}
			defer release()
			if err != nil {
				// The client has the stream; end it with the refusal instead of
				// leaving it open. The structured detail keeps the refusal's own
				// status for the host's routing.
				closeHostStreamWith(pump.target, err.Error(), err)
				return
			}
			if len(frames) > 0 {
				attemptPlan.rememberRescue(attemptStage)
			}
			if !pump.deliver(frames) {
				return
			}
			pump.run()
		}()
		select {
		case res := <-ready:
			if res.err != nil {
				started <- false
				<-done
				if res.channelCheck {
					if nextPlan, nextMode, ok := plan.nextChannelRescue(rescueStage); ok {
						plan, rescueStage = nextPlan, nextMode
						continue
					}
				}
				release()
				return nil, res.err
			}
			started <- true
		case <-time.After(firstFrameWindow):
			started <- true
		}
		return map[string]any{"headers": http.Header{"Content-Type": {"text/event-stream"}}}, nil
	}
}

// countTokens is not supported: WorkBuddy documents no token-count endpoint, and
// a guess would misbill clients that trust it.
func countTokens() (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, pluginabi.NewError("not_supported", "WorkBuddy does not provide a verified token-count endpoint", http.StatusNotImplemented)
}
