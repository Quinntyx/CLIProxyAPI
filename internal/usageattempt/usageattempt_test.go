package usageattempt

import (
	"context"
	"testing"
)

func outcomeOf(t *testing.T, ctx context.Context) <-chan Outcome {
	t.Helper()
	got := make(chan Outcome, 1)
	AfterEnd(ctx, func(o Outcome) { got <- o })
	return got
}

func TestWaitersRunWhenTheAttemptEnds(t *testing.T) {
	if o := <-outcomeOf(t, context.Background()); o != (Outcome{}) {
		t.Fatalf("untracked outcome = %+v", o)
	}

	ctx := Start(context.Background())
	got := outcomeOf(t, ctx)
	select {
	case o := <-got:
		t.Fatalf("waiter ran before the attempt ended: %+v", o)
	default:
	}
	Finish(ctx)
	if o := <-got; o.Aborted || o.EndedAt.IsZero() {
		t.Fatalf("outcome = %+v", o)
	}
	// After the end, waiters run at once with the same outcome.
	if o := <-outcomeOf(t, ctx); o.EndedAt.IsZero() {
		t.Fatalf("late outcome = %+v", o)
	}
}

func TestNextAttemptEndsThePreviousOne(t *testing.T) {
	first := Start(context.Background())
	got := outcomeOf(t, first)
	Start(first)
	if o := <-got; o.EndedAt.IsZero() {
		t.Fatalf("previous attempt not ended: %+v", o)
	}
}

func TestCancellationEndsAnAttemptWithoutAborting(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx := Start(parent)
	got := outcomeOf(t, ctx)
	cancel()
	// The proxy also cancels attempts it has finished, so this is no abort.
	if o := <-got; o.Aborted || o.EndedAt.IsZero() {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestStreamOwnsAHandedOffAttempt(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx := Start(parent)
	Handoff(ctx)
	got := outcomeOf(t, ctx)
	cancel()
	select {
	case o := <-got:
		t.Fatalf("cancellation ended a stream-owned attempt: %+v", o)
	default:
	}
	Abort(ctx)
	Finish(ctx)
	if o := <-got; !o.Aborted {
		t.Fatal("stream abort lost")
	}
}

func TestGroupEndsAllButHandedOffAttempts(t *testing.T) {
	ctx, end := WithGroup(context.Background())
	failed := Start(ctx)
	streamed := Start(context.WithoutCancel(ctx))
	Handoff(streamed)
	failedDone, streamedDone := outcomeOf(t, failed), outcomeOf(t, streamed)
	end()
	<-failedDone
	select {
	case o := <-streamedDone:
		t.Fatalf("handed-off attempt ended with the call: %+v", o)
	default:
	}
	Finish(streamed)
	<-streamedDone
}

func TestAbortAfterTheResponseEndedIsIgnored(t *testing.T) {
	for _, tc := range []struct{ format, last string }{
		{"claude", "event: message_stop\ndata: {\"type\":\"message_stop\"}"},
		{"claude", `data: {"type" : "message_stop"}`},
		{"openai-response", `{"type":"response.completed","response":{"id":"resp_1"}}`},
		{"openai-response", "{\"type\":\n \"response.incomplete\"}"},
		{"openai", `data: [DONE]`},
	} {
		ctx := Start(context.Background())
		Delivered(ctx, tc.format, []byte(tc.last))
		Abort(ctx)
		Finish(ctx)
		if o := <-outcomeOf(t, ctx); o.Aborted {
			t.Fatalf("%s %q: client that left after the last event reported aborted", tc.format, tc.last)
		}
	}
	// Text that merely mentions a terminator does not end the response.
	ctx := Start(context.Background())
	Delivered(ctx, "openai", []byte(`{"choices":[{"delta":{"content":"[DONE] \"type\":\"message_stop\""}}]}`))
	Delivered(ctx, "claude", []byte(`{"type":"content_block_delta","delta":{"text":"\"type\":\"message_stop\""}}`))
	Abort(ctx)
	Finish(ctx)
	if o := <-outcomeOf(t, ctx); !o.Aborted {
		t.Fatal("terminator text inside content ended the response")
	}
}

func TestIgnoredAttemptNeverHolds(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx := Start(parent)
	Ignore(ctx)
	got := outcomeOf(t, ctx)
	select {
	case o := <-got:
		if o != (Outcome{}) {
			t.Fatalf("ignored outcome = %+v", o)
		}
	default:
		t.Fatal("ignored attempt held its waiter")
	}
	Abort(ctx)
	cancel()
	if o := <-outcomeOf(t, ctx); o.Aborted {
		t.Fatal("ignored attempt reported aborted")
	}
}
