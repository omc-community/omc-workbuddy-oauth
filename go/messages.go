package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
)

// CPA negotiates one executor format from the client's protocol, not the
// WorkBuddy site/model pair. Only Messages-only routes need a local bridge.
type messagesBridge struct {
	model                string
	original, translated []byte
	state                any
}

func messagesRequest(model string, payload []byte) ([]byte, error) {
	req := builtin.Registry().TranslateRequestEnvelope(context.Background(), translator.FormatOpenAI, translator.FormatClaude, translator.RequestEnvelope{
		Format: translator.FormatOpenAI, Model: model, Stream: true, Body: payload,
	})
	if req.Err != nil || len(req.Body) == 0 {
		return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "Cannot translate this chat to Messages", http.StatusBadRequest)
	}
	if !bytes.Contains(req.Body, []byte(`"thinking"`)) {
		return req.Body, nil
	}
	return normalizeMessagesThinking(req.Body)
}

// The standalone translator does not run CPA's native executor checks. Keep
// forced tool selection and the caller's output limit ahead of reasoning.
func normalizeMessagesThinking(body []byte) ([]byte, error) {
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber() // Preserve large integers in tool inputs and schemas.
	if err := decoder.Decode(&doc); err != nil {
		return nil, pluginabi.NewError(pluginabi.ErrorCodeRequestScoped, "Invalid translated Messages request", http.StatusBadRequest)
	}
	thinking, _ := doc["thinking"].(map[string]any)
	choice, _ := doc["tool_choice"].(map[string]any)
	switch {
	case choice["type"] == "any" || choice["type"] == "tool":
		delete(doc, "thinking")
		if output, ok := doc["output_config"].(map[string]any); ok {
			delete(output, "effort")
			if len(output) == 0 {
				delete(doc, "output_config")
			}
		}
	case thinking["type"] == "enabled":
		limit, _ := doc["max_tokens"].(json.Number)
		maxTokens, _ := limit.Int64()
		budget, _ := thinking["budget_tokens"].(json.Number)
		tokens, _ := budget.Int64()
		// Manual thinking needs at least 1024 tokens and room for output.
		if maxTokens <= 1024 || (tokens > 0 && tokens < 1024) {
			delete(doc, "thinking")
		} else if tokens >= maxTokens {
			thinking["budget_tokens"] = maxTokens - 1
		} else {
			return body, nil
		}
	default:
		return body, nil
	}
	return json.Marshal(doc)
}

func (b *messagesBridge) chatChunks(frame sseFrame) [][]byte {
	if b == nil {
		return [][]byte{frame.Data}
	}
	return builtin.Registry().TranslateStream(context.Background(), translator.FormatClaude, translator.FormatOpenAI,
		b.model, b.original, b.translated, framedEvent(frame.Data), &b.state)
}
