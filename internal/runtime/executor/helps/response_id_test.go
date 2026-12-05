package helps

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestExtractClientResponseID(t *testing.T) {
	cases := []struct {
		name    string
		format  sdktranslator.Format
		payload string
		want    string
	}{
		{"anthropic sse event", sdktranslator.FormatClaude,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_01ABC\",\"type\":\"message\",\"model\":\"claude-opus-5-5\"}}\n\n", "msg_01ABC"},
		{"anthropic sse delta", sdktranslator.FormatClaude,
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n", ""},
		{"anthropic json", sdktranslator.FormatClaude,
			`{"id":"msg_01JSON","type":"message","role":"assistant","content":[]}`, "msg_01JSON"},
		{"anthropic error json", sdktranslator.FormatClaude,
			`{"type":"error","error":{"type":"overloaded_error"}}`, ""},
		{"responses created sse", sdktranslator.FormatOpenAIResponse,
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_123\",\"object\":\"response\"}}\n\n", "resp_123"},
		{"responses websocket frame", sdktranslator.FormatOpenAIResponse,
			`{"type":"response.in_progress","response":{"id":"resp_ws","object":"response"}}`, "resp_ws"},
		{"responses item event", sdktranslator.FormatOpenAIResponse,
			`{"type":"response.output_item.added","item":{"id":"msg_item"}}`, ""},
		{"responses json", sdktranslator.FormatOpenAIResponse,
			`{"id":"resp_json","object":"response","status":"completed"}`, "resp_json"},
		{"chat completion chunk", sdktranslator.FormatOpenAI,
			"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[]}\n\n", "chatcmpl-1"},
		{"chat completion json", sdktranslator.FormatOpenAI,
			`{"id":"chatcmpl-2","object":"chat.completion","choices":[]}`, "chatcmpl-2"},
		{"gemini is not observed", sdktranslator.FormatGemini,
			`{"responseId":"abc","candidates":[]}`, ""},
		{"anthropic id in wrong format", sdktranslator.FormatOpenAI,
			`{"id":"msg_01ABC","type":"message"}`, ""},
		{"non-string id", sdktranslator.FormatClaude,
			`{"id":42,"type":"message"}`, ""},
		{"id with whitespace", sdktranslator.FormatClaude,
			`{"id":"msg 01","type":"message"}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractClientResponseID(tc.format, []byte(tc.payload)); got != tc.want {
				t.Fatalf("extractClientResponseID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReporterKeepsFirstClientResponseID(t *testing.T) {
	reporter := &UsageReporter{}
	reporter.ObserveClientResponseID(sdktranslator.FormatClaude, []byte(`data: {"type":"ping"}`))
	reporter.ObserveClientResponseID(sdktranslator.FormatClaude, []byte(`data: {"type":"message_start","message":{"id":"msg_first"}}`))
	reporter.ObserveClientResponseID(sdktranslator.FormatClaude, []byte(`data: {"type":"message_start","message":{"id":"msg_second"}}`))
	if got := reporter.buildRecord(usage.Detail{}, false).ResponseID; got != "msg_first" {
		t.Fatalf("record ResponseID = %q, want msg_first", got)
	}
}
