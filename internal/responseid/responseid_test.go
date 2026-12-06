package responseid

import (
	"context"
	"strings"
	"testing"
)

func TestDeliveredFormats(t *testing.T) {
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
		{"sse event split over data lines", "claude",
			"event: message_start\ndata: {\"type\":\"message_start\",\ndata: \"message\":{\"id\":\"msg_split\"}}\n\n", "msg_split"},
		{"crlf sse", "openai",
			"data: {\"id\":\"chatcmpl-crlf\",\"object\":\"chat.completion.chunk\"}\r\n\r\n", "chatcmpl-crlf"},
		{"responses completed without object", "openai-response",
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_done\",\"status\":\"completed\"}}\n\n", "resp_done"},
		{"sse event without trailing blank line", "claude",
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_tail\"}}", "msg_tail"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithCapture(context.Background())
			Deliver(ctx, tc.format, []byte(tc.payload))
			Finish(ctx)
			if got := Current(ctx); got != tc.want {
				t.Fatalf("delivered id = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEventSplitAcrossChunks(t *testing.T) {
	event := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_chunks\"}}\n\n"
	ctx := WithCapture(context.Background())
	for i := 0; i < len(event); i += 7 {
		Deliver(ctx, "claude", []byte(event[i:min(i+7, len(event))]))
	}
	if got := Current(ctx); got != "msg_chunks" {
		t.Fatalf("delivered id = %q", got)
	}
}

func TestUnterminatedEventPerChunk(t *testing.T) {
	ctx := WithCapture(context.Background())
	Deliver(ctx, "openai-response", []byte("event: response.created"))
	Deliver(ctx, "openai-response", []byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_line\",\"object\":\"response\"}}"))
	if got := Current(ctx); got != "resp_line" {
		t.Fatalf("delivered id = %q", got)
	}
}

func TestFirstDeliveredIDWins(t *testing.T) {
	ctx := WithCapture(context.Background())
	Deliver(ctx, "claude", []byte("data: {\"type\":\"ping\"}\n\n"))
	Deliver(ctx, "claude", []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_first\"}}\n\n"))
	Deliver(ctx, "claude", []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_second\"}}\n\n"))
	if got := Current(ctx); got != "msg_first" {
		t.Fatalf("delivered id = %q", got)
	}
}

func TestAfterFinalWaitsForTheAttemptToEnd(t *testing.T) {
	got := make(chan string, 1)
	AfterFinal(context.Background(), func(f Final) { got <- f.ID })
	if id := <-got; id != "" {
		t.Fatalf("without capture: %q", id)
	}

	ctx := WithCapture(context.Background())
	AfterFinal(ctx, func(f Final) { got <- f.ID })
	Deliver(ctx, "openai-response", []byte(`{"type":"response.created","response":{"id":"resp_1","object":"response"}}`))
	select {
	case id := <-got:
		t.Fatalf("waiter ran before the attempt ended: %q", id)
	default:
	}
	Finish(ctx)
	if id := <-got; id != "resp_1" {
		t.Fatalf("waiter id = %q", id)
	}
	// After the end, waiters run at once and later output is ignored.
	Deliver(ctx, "openai-response", []byte(`{"id":"resp_late","object":"response"}`))
	AfterFinal(ctx, func(f Final) { got <- f.ID })
	if id := <-got; id != "resp_1" {
		t.Fatalf("late waiter id = %q", id)
	}
}

func TestNextAttemptEndsThePreviousOne(t *testing.T) {
	first := WithCapture(context.Background())
	got := make(chan string, 1)
	AfterFinal(first, func(f Final) { got <- f.ID })
	second := WithCapture(first)
	if id := <-got; id != "" {
		t.Fatalf("abandoned attempt id = %q, want none", id)
	}
	if Current(second) != "" {
		t.Fatal("next attempt inherited an id")
	}
}

func TestCancelledContextEndsTheAttempt(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx := WithCapture(parent)
	Deliver(ctx, "claude", []byte(`{"type":"message_start","message":{"id":"msg_gone"}}`))
	got := make(chan Final, 1)
	AfterFinal(ctx, func(f Final) { got <- f })
	cancel()
	final := <-got
	// Cancellation alone is not an abort: the proxy also cancels finished attempts.
	if final.ID != "msg_gone" || final.Aborted || final.EndedAt.IsZero() {
		t.Fatalf("final = %+v, want msg_gone, not aborted, with an end time", final)
	}
}

func TestStreamOwnsAHandedOffCapture(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx := WithCapture(parent)
	Handoff(ctx)
	got := make(chan Final, 1)
	AfterFinal(ctx, func(f Final) { got <- f })
	cancel()
	select {
	case final := <-got:
		t.Fatalf("cancellation ended a stream-owned capture: %+v", final)
	default:
	}
	// The stream decides the abort before it ends the attempt.
	Abort(ctx)
	Finish(ctx)
	if final := <-got; !final.Aborted {
		t.Fatal("stream abort lost")
	}
}

func TestAbortAfterTheResponseEndedIsIgnored(t *testing.T) {
	for format, last := range map[string]string{
		"claude":          `event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
		"openai-response": `{"type":"response.completed","response":{"id":"resp_1","object":"response"}}`,
		"openai":          `data: [DONE]`,
		// Passthrough forwards upstream bytes as they are, spacing included.
		"claude ":          `data: {"type" : "message_stop"}`,
		"openai-response ": "{\"type\":\n \"response.incomplete\"}",
	} {
		format = strings.TrimSpace(format)
		ctx := WithCapture(context.Background())
		Deliver(ctx, format, []byte(last))
		Abort(ctx)
		Finish(ctx)
		got := make(chan Final, 1)
		AfterFinal(ctx, func(f Final) { got <- f })
		if final := <-got; final.Aborted {
			t.Fatalf("%s: client that left after the last event reported aborted", format)
		}
	}
	// Text that merely mentions the terminator does not end the response.
	ctx := WithCapture(context.Background())
	Deliver(ctx, "openai", []byte(`{"id":"c","object":"chat.completion.chunk","choices":[{"delta":{"content":"[DONE] \"type\":\"message_stop\""}}]}`))
	Abort(ctx)
	Finish(ctx)
	got := make(chan Final, 1)
	AfterFinal(ctx, func(f Final) { got <- f })
	if final := <-got; !final.Aborted {
		t.Fatal("terminator text inside content ended the response")
	}
}

func TestIgnoredCaptureDeliversNothing(t *testing.T) {
	ctx := WithCapture(context.Background())
	Ignore(ctx)
	Deliver(ctx, "openai-response", []byte(`{"id":"resp_x","object":"response"}`))
	Finish(ctx)
	if got := Current(ctx); got != "" {
		t.Fatalf("ignored capture id = %q", got)
	}
}

func TestSplitInsideFieldNameOrJSON(t *testing.T) {
	ctx := WithCapture(context.Background())
	Deliver(ctx, "claude", []byte("event: message_start\nda"))
	Deliver(ctx, "claude", []byte("ta: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_field\"}}\n\n"))
	if got := Current(ctx); got != "msg_field" {
		t.Fatalf("field split: id = %q", got)
	}

	ctx = WithCapture(context.Background())
	Deliver(ctx, "openai", []byte(`{"id":"chatcmpl-sp`))
	Deliver(ctx, "openai", []byte(`lit","object":"chat.completion"}`))
	if got := Current(ctx); got != "chatcmpl-split" {
		t.Fatalf("json split: id = %q", got)
	}
}

func TestAttemptGroupEndsAllButHandedOffCaptures(t *testing.T) {
	ctx, end := WithAttempts(context.Background())
	failed := WithCapture(ctx)
	streamed := WithCapture(context.WithoutCancel(ctx))
	Handoff(streamed)
	results := make(chan string, 2)
	AfterFinal(failed, func(f Final) { results <- "failed:" + f.ID })
	AfterFinal(streamed, func(f Final) { results <- "streamed:" + f.ID })
	end()
	if got := <-results; got != "failed:" {
		t.Fatalf("first release = %q", got)
	}
	select {
	case got := <-results:
		t.Fatalf("handed-off capture ended with the call: %q", got)
	default:
	}
	Finish(streamed)
	if got := <-results; got != "streamed:" {
		t.Fatalf("handed-off release = %q", got)
	}
}

func TestAbort(t *testing.T) {
	ctx := WithCapture(context.Background())
	Abort(ctx)
	Finish(ctx)
	got := make(chan Final, 1)
	AfterFinal(ctx, func(f Final) { got <- f })
	if final := <-got; !final.Aborted {
		t.Fatal("abort not recorded")
	}
}

func TestIgnoredCaptureNeverHolds(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx := WithCapture(parent)
	Ignore(ctx)
	got := make(chan Final, 1)
	// The attempt is still open, yet an ignored capture answers at once.
	AfterFinal(ctx, func(f Final) { got <- f })
	select {
	case final := <-got:
		if final != (Final{}) {
			t.Fatalf("ignored capture final = %+v", final)
		}
	default:
		t.Fatal("ignored capture held its waiter")
	}
	// Closing the socket does not mark its earlier responses aborted.
	Abort(ctx)
	cancel()
	AfterFinal(ctx, func(f Final) { got <- f })
	if final := <-got; final.Aborted {
		t.Fatal("ignored capture reported aborted")
	}
}

func TestWithoutClientIDRecordsNoID(t *testing.T) {
	ctx := WithCapture(WithoutClientID(context.Background()))
	Deliver(ctx, "openai-response", []byte(`{"id":"resp_hidden","object":"response"}`))
	got := make(chan Final, 1)
	AfterFinal(ctx, func(f Final) { got <- f })
	if final := <-got; final.ID != "" {
		t.Fatalf("suppressed call recorded %q", final.ID)
	}
}

func TestLongAndObjectlessIDs(t *testing.T) {
	long := "msg_" + strings.Repeat("a", 1000)
	ctx := WithCapture(context.Background())
	Deliver(ctx, "claude", []byte(`{"type":"message","id":"`+long+`"}`))
	if got := Current(ctx); got != long {
		t.Fatalf("long id dropped: %d bytes", len(got))
	}
	ctx = WithCapture(context.Background())
	Deliver(ctx, "openai", []byte(`{"id":"chatcmpl-noobj","choices":[]}`))
	if got := Current(ctx); got != "chatcmpl-noobj" {
		t.Fatalf("chat id without object = %q", got)
	}
	ctx = WithCapture(context.Background())
	Deliver(ctx, "openai", []byte(`{"id":"not-a-completion"}`))
	if got := Current(ctx); got != "" {
		t.Fatalf("id from a non-completion body = %q", got)
	}
	if Clean("a b") != "" || Clean(strings.Repeat("x", maxIDLength+1)) != "" || Clean("msg_1") != "msg_1" {
		t.Fatal("Clean")
	}
}

func TestResponsesCompactionID(t *testing.T) {
	ctx := WithCapture(context.Background())
	Deliver(ctx, "openai-response", []byte(`{"id":"resp_compact","object":"response.compaction","usage":{"input_tokens":1}}`))
	if got := Current(ctx); got != "resp_compact" {
		t.Fatalf("compaction id = %q", got)
	}
}
