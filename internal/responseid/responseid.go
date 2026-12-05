// Package responseid captures the response id a client receives for one upstream
// attempt, read from response output in the client's format.
package responseid

import (
	"bytes"
	"context"
	"sync/atomic"

	"github.com/tidwall/gjson"
)

// Client response formats whose response id is captured; the values match the
// translator format names.
const (
	responseFormatClaude          = "claude"
	responseFormatOpenAI          = "openai"
	responseFormatOpenAIResponses = "openai-response"
)

// maxResponseIDLength bounds an upstream-controlled id before it reaches usage records.
const maxResponseIDLength = 256

type holder struct {
	id atomic.Pointer[string]
}

type contextKey struct{}

// WithCapture starts capturing the client-visible response id of one
// upstream attempt. The returned context shadows any capture of an earlier attempt.
func WithCapture(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, contextKey{}, &holder{})
}

// Observe records the first response id found in payloads, which must be
// output exactly as sent to the client in the given response format. It is a no-op
// outside an attempt started with WithCapture or once an id is known.
func Observe(ctx context.Context, format string, payloads ...[]byte) {
	if ctx == nil {
		return
	}
	h, _ := ctx.Value(contextKey{}).(*holder)
	if h == nil || h.id.Load() != nil {
		return
	}
	for _, payload := range payloads {
		if id := extract(format, payload); id != "" {
			h.id.CompareAndSwap(nil, &id)
			return
		}
	}
}

// Discard forgets the id captured so far, for output the executor buffered and
// then dropped without sending it to the client.
func Discard(ctx context.Context) {
	if ctx == nil {
		return
	}
	if h, _ := ctx.Value(contextKey{}).(*holder); h != nil {
		h.id.Store(nil)
	}
}

// FromContext returns the response id captured for the current attempt.
func FromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	h, _ := ctx.Value(contextKey{}).(*holder)
	if h == nil {
		return ""
	}
	if id := h.id.Load(); id != nil {
		return *id
	}
	return ""
}

// extractResponseID reads the response id from a JSON body, a websocket frame, or
// SSE text that may hold several lines.
func extract(format string, payload []byte) string {
	switch format {
	case responseFormatClaude, responseFormatOpenAI, responseFormatOpenAIResponses:
	default:
		return ""
	}
	rest := bytes.TrimSpace(payload)
	if len(rest) > 0 && rest[0] == '{' && gjson.ValidBytes(rest) {
		return fromJSON(format, rest)
	}
	for len(rest) > 0 {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if len(data) == 0 || data[0] != '{' || !gjson.ValidBytes(data) {
			continue
		}
		if id := fromJSON(format, data); id != "" {
			return id
		}
	}
	return ""
}

func fromJSON(format string, data []byte) string {
	var id gjson.Result
	switch format {
	case responseFormatClaude:
		switch gjson.GetBytes(data, "type").String() {
		case "message_start":
			id = gjson.GetBytes(data, "message.id")
		case "message":
			id = gjson.GetBytes(data, "id")
		}
	case responseFormatOpenAIResponses:
		if gjson.GetBytes(data, "object").String() == "response" {
			id = gjson.GetBytes(data, "id")
		} else if gjson.GetBytes(data, "response.object").String() == "response" || gjson.GetBytes(data, "type").String() == "response.created" {
			id = gjson.GetBytes(data, "response.id")
		}
	case responseFormatOpenAI:
		switch gjson.GetBytes(data, "object").String() {
		case "chat.completion", "chat.completion.chunk":
			id = gjson.GetBytes(data, "id")
		}
	}
	if id.Type != gjson.String {
		return ""
	}
	value := id.String()
	if value == "" || len(value) > maxResponseIDLength {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] <= ' ' || value[i] == 0x7f {
			return ""
		}
	}
	return value
}
