// Package usageattempt tracks when an upstream attempt ends and whether its client
// left before the response did, so the request ledger can append each attempt's
// row once the attempt is over.
package usageattempt

import (
	"bytes"
	"context"
	"sync"
	"time"
)

// Outcome is how one attempt ended.
type Outcome struct {
	// Aborted reports that the client stopped receiving before the response ended.
	Aborted bool
	// EndedAt is when the attempt ended; zero when the attempt was not tracked.
	EndedAt time.Time
}

type contextKey struct{}

type groupKey struct{}

// group collects the attempts started during one conductor call.
type group struct {
	mu       sync.Mutex
	attempts []*attempt
}

type attempt struct {
	mu      sync.Mutex
	ended   bool
	ignored bool
	aborted bool
	// handedOff marks an attempt whose stream outlives the call that started it.
	handedOff bool
	// completed marks delivered output that ended the response, after which the
	// client can no longer miss any of it.
	completed bool
	endedAt   time.Time
	waiters   []func(Outcome)
}

// Start begins tracking one upstream attempt. An attempt already in ctx has ended,
// so it is finished first. The attempt also ends when ctx is done, unless a stream
// owns it, so waiters are always released.
func Start(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	Finish(ctx)
	a := &attempt{}
	if g, _ := ctx.Value(groupKey{}).(*group); g != nil {
		g.mu.Lock()
		g.attempts = append(g.attempts, a)
		g.mu.Unlock()
	}
	ctx = context.WithValue(ctx, contextKey{}, a)
	context.AfterFunc(ctx, a.cancel)
	return ctx
}

// WithGroup scopes the attempts started under ctx to one call; the returned
// function ends each of them except an attempt handed off to a stream.
func WithGroup(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	g := &group{}
	return context.WithValue(ctx, groupKey{}, g), func() {
		g.mu.Lock()
		attempts := g.attempts
		g.attempts = nil
		g.mu.Unlock()
		for _, a := range attempts {
			a.mu.Lock()
			owned := a.handedOff
			a.mu.Unlock()
			if !owned {
				a.finish()
			}
		}
	}
}

// Handoff transfers the attempt to a stream, which alone ends it and decides
// whether the client aborted.
func Handoff(ctx context.Context) {
	if a := from(ctx); a != nil {
		a.mu.Lock()
		a.handedOff = true
		a.mu.Unlock()
	}
}

// Delivered notes output sent to the client in the given response format, so an
// abort after the response's last event is ignored.
func Delivered(ctx context.Context, format string, payload []byte) {
	a := from(ctx)
	if a == nil || !endsResponse(format, payload) {
		return
	}
	a.mu.Lock()
	a.completed = true
	a.mu.Unlock()
}

// Finish ends the attempt and releases its waiters.
func Finish(ctx context.Context) {
	if a := from(ctx); a != nil {
		a.finish()
	}
}

// Abort marks an attempt whose client stopped receiving before the response
// ended. It has no effect once the delivered output has ended the response.
func Abort(ctx context.Context) {
	if a := from(ctx); a != nil {
		a.mu.Lock()
		if !a.completed {
			a.aborted = true
		}
		a.mu.Unlock()
	}
}

// Ignore stops tracking an attempt that carries several responses, such as a
// websocket session; its records are never held for the attempt's end.
func Ignore(ctx context.Context) {
	if a := from(ctx); a != nil {
		a.mu.Lock()
		a.ignored = true
		a.mu.Unlock()
	}
}

// AfterEnd calls fn with the attempt's outcome once the attempt has ended:
// immediately when it already has, when ctx tracks no attempt or when the attempt
// is ignored (with a zero Outcome), and on a separate goroutine otherwise.
func AfterEnd(ctx context.Context, fn func(Outcome)) {
	a := from(ctx)
	if a == nil {
		fn(Outcome{})
		return
	}
	a.mu.Lock()
	switch {
	case a.ignored:
		a.mu.Unlock()
		fn(Outcome{})
	case a.ended:
		outcome := a.outcome()
		a.mu.Unlock()
		fn(outcome)
	default:
		a.waiters = append(a.waiters, fn)
		a.mu.Unlock()
	}
}

func from(ctx context.Context) *attempt {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(contextKey{}).(*attempt)
	return a
}

// cancel ends an attempt whose context ended first. A stream that owns the
// attempt is left to end it after deciding whether the client aborted.
func (a *attempt) cancel() {
	a.mu.Lock()
	owned := a.handedOff
	a.mu.Unlock()
	if !owned {
		a.finish()
	}
}

func (a *attempt) finish() {
	a.mu.Lock()
	if a.ended {
		a.mu.Unlock()
		return
	}
	a.ended, a.endedAt = true, time.Now()
	outcome, waiters := a.outcome(), a.waiters
	a.waiters = nil
	a.mu.Unlock()
	if len(waiters) > 0 {
		go func() {
			for _, waiter := range waiters {
				waiter(outcome)
			}
		}()
	}
}

// outcome is the result of an ended attempt; a.mu must be held.
func (a *attempt) outcome() Outcome {
	return Outcome{Aborted: a.aborted && !a.ignored, EndedAt: a.endedAt}
}

// endsResponse reports whether delivered output carries the event that ends a
// streamed response.
func endsResponse(format string, payload []byte) bool {
	switch format {
	case "claude":
		return hasType(payload, "message_stop")
	case "openai-response":
		return hasType(payload, "response.completed", "response.incomplete", "response.failed")
	case "openai":
		// The terminator arrives as its own chunk, with or without SSE framing.
		data := bytes.TrimSpace(payload)
		if rest, ok := bytes.CutPrefix(data, []byte("data:")); ok {
			data = bytes.TrimSpace(rest)
		}
		return bytes.Equal(data, []byte("[DONE]"))
	}
	return false
}

// hasType reports whether payload contains a JSON member "type" whose value is
// one of values, with any whitespace around the colon. Quotes inside JSON string
// values are escaped, so response text cannot produce such a member.
func hasType(payload []byte, values ...string) bool {
	key := []byte(`"type"`)
	for rest := payload; ; {
		i := bytes.Index(rest, key)
		if i < 0 {
			return false
		}
		rest = rest[i+len(key):]
		value := bytes.TrimLeft(rest, " \t\r\n")
		if len(value) == 0 || value[0] != ':' {
			continue
		}
		value = bytes.TrimLeft(value[1:], " \t\r\n")
		for _, want := range values {
			if bytes.HasPrefix(value, []byte(`"`+want+`"`)) {
				return true
			}
		}
	}
}
