// Package responseid captures the response id a client receives for one upstream
// attempt. The conductor feeds it exactly the output it delivers to the client, so
// buffered, discarded or nested-executor output can never supply an id.
package responseid

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Client response formats whose response id is captured; the values match the
// translator format names.
const (
	formatClaude          = "claude"
	formatOpenAI          = "openai"
	formatOpenAIResponses = "openai-response"
)

const (
	// maxIDLength only guards usage records against a runaway upstream value; real
	// response ids are far shorter.
	maxIDLength = 4096
	// maxPending bounds the bytes held while an event is split across chunks.
	maxPending = 1 << 20
)

type contextKey struct{}

type groupKey struct{}

type suppressKey struct{}

// Final is the outcome of one attempt as the client saw it.
type Final struct {
	// ID is the response id delivered to the client, or "" when none was observed.
	ID string
	// Aborted reports that the client stopped receiving before the attempt ended.
	Aborted bool
	// EndedAt is when the attempt ended; zero when there was no capture.
	EndedAt time.Time
}

// group collects the captures started during one conductor call.
type group struct {
	mu       sync.Mutex
	captures []*capture
}

// capture holds one attempt's state. The id is searched until found; the capture
// becomes final when the attempt ends, and only then are waiters told the id.
type capture struct {
	mu       sync.Mutex
	format   string
	pending  []byte
	id       string
	searched bool
	final    bool
	ignored  bool
	aborted  bool
	// handedOff marks a capture whose stream outlives the call that started it.
	handedOff bool
	// completed marks delivered output that ended the response, after which the
	// client can no longer miss any of it.
	completed bool
	endedAt   time.Time
	waiters   []func(Final)
}

// WithoutClientID marks a call whose output the handler reshapes into a response
// that carries no id of its own, such as an image result built from a Responses
// stream; its attempts then record no id.
func WithoutClientID(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, suppressKey{}, true)
}

// WithCapture starts capturing one upstream attempt. A capture already in ctx
// belongs to the previous attempt, which has ended, so it is finished first. The
// capture also finishes when ctx is done, unless a stream owns it, so waiters are
// always released.
func WithCapture(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	Finish(ctx)
	if suppressed, _ := ctx.Value(suppressKey{}).(bool); suppressed {
		return context.WithValue(ctx, contextKey{}, (*capture)(nil))
	}
	c := &capture{}
	if g, _ := ctx.Value(groupKey{}).(*group); g != nil {
		g.mu.Lock()
		g.captures = append(g.captures, c)
		g.mu.Unlock()
	}
	ctx = context.WithValue(ctx, contextKey{}, c)
	context.AfterFunc(ctx, c.cancel)
	return ctx
}

// WithAttempts scopes the captures started under ctx to one call; the returned
// function ends each of them except a capture handed off to a stream.
func WithAttempts(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	g := &group{}
	return context.WithValue(ctx, groupKey{}, g), func() {
		g.mu.Lock()
		captures := g.captures
		g.captures = nil
		g.mu.Unlock()
		for _, c := range captures {
			c.mu.Lock()
			owned := c.handedOff
			c.mu.Unlock()
			if !owned {
				c.finish()
			}
		}
	}
}

// Handoff transfers the attempt's capture to a stream, which alone finishes it
// and decides whether the client aborted.
func Handoff(ctx context.Context) {
	if c := from(ctx); c != nil {
		c.mu.Lock()
		c.handedOff = true
		c.mu.Unlock()
	}
}

// Deliver records output sent to the client in the given response format.
func Deliver(ctx context.Context, format string, payload []byte) {
	if c := from(ctx); c != nil {
		c.deliver(format, payload)
	}
}

// Finish marks the attempt as ended and releases waiters with the captured id.
func Finish(ctx context.Context) {
	if c := from(ctx); c != nil {
		c.finish()
	}
}

// Abort marks an attempt whose client stopped receiving before the response
// ended. It has no effect once the delivered output has ended the response.
func Abort(ctx context.Context) {
	if c := from(ctx); c != nil {
		c.mu.Lock()
		if !c.completed {
			c.aborted = true
		}
		c.mu.Unlock()
	}
}

// Ignore stops capturing for an attempt that carries several responses, whose
// records set their ids explicitly and are never held for the attempt's end.
func Ignore(ctx context.Context) {
	if c := from(ctx); c != nil {
		c.mu.Lock()
		c.ignored, c.id, c.pending = true, "", nil
		c.mu.Unlock()
	}
}

// Current returns the id delivered so far, or "".
func Current(ctx context.Context) string {
	c := from(ctx)
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.id
}

// AfterFinal calls fn with the attempt's outcome once the attempt has ended:
// immediately when it already has, when there is no capture (with a zero Final) or
// when the capture is ignored, and on a separate goroutine otherwise.
func AfterFinal(ctx context.Context, fn func(Final)) {
	c := from(ctx)
	if c == nil {
		fn(Final{})
		return
	}
	c.mu.Lock()
	if c.ignored {
		c.mu.Unlock()
		fn(Final{})
		return
	}
	if c.final {
		final := c.result()
		c.mu.Unlock()
		fn(final)
		return
	}
	c.waiters = append(c.waiters, fn)
	c.mu.Unlock()
}

// Clean returns id when it is usable as a recorded response id, else "".
func Clean(id string) string {
	if id == "" || len(id) > maxIDLength {
		return ""
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] == 0x7f {
			return ""
		}
	}
	return id
}

func from(ctx context.Context) *capture {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(contextKey{}).(*capture)
	return c
}

func (c *capture) deliver(format string, payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.final || c.ignored || !supported(format) {
		return
	}
	if !c.completed && endsResponse(format, payload) {
		c.completed = true
	}
	if c.searched {
		return
	}
	c.format = format
	if completeFieldLine(c.pending) {
		c.pending = append(c.pending, '\n')
	}
	c.pending = append(c.pending, bytes.ReplaceAll(payload, []byte("\r"), nil)...)
	c.scan(false)
}

// cancel ends an attempt whose context ended first. A stream that owns the
// capture is left to finish it after deciding whether the client aborted.
func (c *capture) cancel() {
	c.mu.Lock()
	owned := c.handedOff
	c.mu.Unlock()
	if !owned {
		c.finish()
	}
}

func (c *capture) finish() {
	c.mu.Lock()
	if c.final {
		c.mu.Unlock()
		return
	}
	if !c.searched && !c.ignored {
		c.scan(true)
	}
	c.final, c.endedAt = true, time.Now()
	final, waiters := c.result(), c.waiters
	c.waiters, c.pending = nil, nil
	c.mu.Unlock()
	if len(waiters) > 0 {
		go func() {
			for _, waiter := range waiters {
				waiter(final)
			}
		}()
	}
}

// result is the outcome of a final capture; c.mu must be held.
func (c *capture) result() Final {
	return Final{ID: c.id, Aborted: c.aborted && !c.ignored, EndedAt: c.endedAt}
}

// scan consumes complete JSON bodies, websocket frames and SSE events from the
// pending bytes, keeping a partial event for the next chunk. At the end of the
// attempt the remainder counts as complete.
func (c *capture) scan(atEnd bool) {
	for !c.searched {
		rest := bytes.TrimLeft(c.pending, " \t\n")
		if len(rest) == 0 {
			c.pending = nil
			return
		}
		var data []byte
		if rest[0] == '{' {
			if !gjson.ValidBytes(rest) {
				break
			}
			data, c.pending = rest, nil
		} else {
			// Translated output arrives one event per chunk without the blank line the
			// handler adds; such a remainder is complete once its data is valid JSON.
			end := bytes.Index(rest, []byte("\n\n"))
			event := rest
			if end >= 0 {
				event = rest[:end]
			}
			data = sseData(event)
			if end < 0 && !atEnd && !gjson.ValidBytes(bytes.TrimSpace(data)) {
				break
			}
			c.pending = nil
			if end >= 0 {
				c.pending = rest[end+2:]
			}
		}
		if id := idFromJSON(c.format, data); id != "" {
			c.id, c.searched, c.pending = id, true, nil
		}
	}
	if len(c.pending) > maxPending {
		c.searched, c.pending = true, nil
	}
}

// completeFieldLine reports whether held bytes end in an SSE field line other
// than data, such as "event: x" sent as its own chunk without a newline. Anything
// else held (a data line, a partial field name, a JSON fragment) is continued by
// the next chunk as is.
func completeFieldLine(pending []byte) bool {
	if len(pending) == 0 || bytes.HasSuffix(pending, []byte("\n")) || bytes.HasPrefix(bytes.TrimLeft(pending, " \t\n"), []byte("{")) {
		return false
	}
	line := pending[bytes.LastIndexByte(pending, '\n')+1:]
	for _, field := range []string{"event:", "id:", "retry:", ":"} {
		if bytes.HasPrefix(line, []byte(field)) {
			return true
		}
	}
	return false
}

// endsResponse reports whether delivered output carries the event that ends a
// streamed response.
func endsResponse(format string, payload []byte) bool {
	switch format {
	case formatClaude:
		return hasType(payload, "message_stop")
	case formatOpenAIResponses:
		return hasType(payload, "response.completed", "response.incomplete", "response.failed")
	case formatOpenAI:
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

func supported(format string) bool {
	switch format {
	case formatClaude, formatOpenAI, formatOpenAIResponses:
		return true
	}
	return false
}

// sseData joins the data lines of one SSE event as the SSE format specifies.
func sseData(event []byte) []byte {
	var data [][]byte
	for _, line := range bytes.Split(event, []byte("\n")) {
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = append(data, bytes.TrimPrefix(value, []byte(" ")))
	}
	return bytes.Join(data, []byte("\n"))
}

func idFromJSON(format string, data []byte) string {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !gjson.ValidBytes(data) {
		return ""
	}
	var id gjson.Result
	switch format {
	case formatClaude:
		switch gjson.GetBytes(data, "type").String() {
		case "message_start":
			id = gjson.GetBytes(data, "message.id")
		case "message":
			id = gjson.GetBytes(data, "id")
		}
	case formatOpenAIResponses:
		// A response or compaction body, or any response.* event, which embeds the
		// response object.
		if object := gjson.GetBytes(data, "object").String(); object == "response" || object == "response.compaction" {
			id = gjson.GetBytes(data, "id")
		} else if strings.HasPrefix(gjson.GetBytes(data, "type").String(), "response.") {
			id = gjson.GetBytes(data, "response.id")
		}
	case formatOpenAI:
		// Some OpenAI-compatible upstreams omit object; the client still sees the id.
		switch gjson.GetBytes(data, "object").String() {
		case "chat.completion", "chat.completion.chunk", "":
			if gjson.GetBytes(data, "choices").Exists() || gjson.GetBytes(data, "object").Exists() {
				id = gjson.GetBytes(data, "id")
			}
		}
	}
	if id.Type != gjson.String {
		return ""
	}
	return Clean(id.String())
}
