package responseid

import (
	"context"
	"testing"
)

func TestExtract(t *testing.T) {
	cases := []struct {
		name    string
		format  string
		payload string
		want    string
	}{
		{"anthropic sse event", "claude",
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_01ABC\",\"type\":\"message\",\"model\":\"claude-opus-5-5\"}}\n\n", "msg_01ABC"},
		{"anthropic sse delta", "claude",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n", ""},
		{"anthropic json", "claude",
			`{"id":"msg_01JSON","type":"message","role":"assistant","content":[]}`, "msg_01JSON"},
		{"anthropic error json", "claude",
			`{"type":"error","error":{"type":"overloaded_error"}}`, ""},
		{"responses created sse", "openai-response",
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_123\",\"object\":\"response\"}}\n\n", "resp_123"},
		{"responses websocket frame", "openai-response",
			`{"type":"response.in_progress","response":{"id":"resp_ws","object":"response"}}`, "resp_ws"},
		{"responses item event", "openai-response",
			`{"type":"response.output_item.added","item":{"id":"msg_item"}}`, ""},
		{"responses json", "openai-response",
			`{"id":"resp_json","object":"response","status":"completed"}`, "resp_json"},
		{"chat completion chunk", "openai",
			"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[]}\n\n", "chatcmpl-1"},
		{"chat completion json", "openai",
			`{"id":"chatcmpl-2","object":"chat.completion","choices":[]}`, "chatcmpl-2"},
		{"gemini is not observed", "gemini",
			`{"responseId":"abc","candidates":[]}`, ""},
		{"anthropic id in wrong format", "openai",
			`{"id":"msg_01ABC","type":"message"}`, ""},
		{"non-string id", "claude",
			`{"id":42,"type":"message"}`, ""},
		{"id with whitespace", "claude",
			`{"id":"msg 01","type":"message"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extract(tc.format, []byte(tc.payload)); got != tc.want {
				t.Fatalf("extract = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCaptureIsPerAttemptAndFirstIDWins(t *testing.T) {
	Observe(context.Background(), "claude", []byte(`{"id":"msg_none","type":"message"}`))
	if got := FromContext(context.Background()); got != "" {
		t.Fatalf("id without capture = %q", got)
	}

	attempt := WithCapture(context.Background())
	Observe(attempt, "claude", []byte(`data: {"type":"ping"}`))
	Observe(attempt, "claude", []byte("event: x\n"), []byte(`data: {"type":"message_start","message":{"id":"msg_first"}}`))
	Observe(attempt, "claude", []byte(`data: {"type":"message_start","message":{"id":"msg_second"}}`))
	if got := FromContext(attempt); got != "msg_first" {
		t.Fatalf("captured id = %q, want msg_first", got)
	}

	retry := WithCapture(attempt)
	if got := FromContext(retry); got != "" {
		t.Fatalf("retry inherited id %q", got)
	}
}
