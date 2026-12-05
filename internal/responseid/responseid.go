// Package responseid captures the response id a client receives for one upstream
// attempt. The conductor feeds it exactly the output it delivers to the client, so
// buffered, discarded or nested-executor output can never supply an id.
package responseid

import (
	"bytes"
	"context"
	"strings"
	"sync"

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
	// maxIDLength bounds an upstream-controlled id before it reaches usage records.
	maxIDLength = 256
	// maxPending bounds the bytes held while an event is split across chunks.
	maxPending = 1 << 20
)

type contextKey struct{}

type groupKey struct{}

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
	waiters   []func(string)
}

// WithCapture starts capturing one upstream attempt. A capture already in ctx
// belongs to the previous attempt, which has ended, so it is finished first. The
// capture also finishes when ctx is done, so waiters are always released.
func WithCapture(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	Finish(ctx)
	c := &capture{}
	if g, _ := ctx.Value(groupKey{}).(*group); g != nil {
		g.mu.Lock()
		g.captures = append(g.captures, c)
		g.mu.Unlock()
	}
	ctx = context.WithValue(ctx, contextKey{}, c)
	context.AfterFunc(ctx, c.finish)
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

// Handoff transfers the attempt's capture to a stream that finishes it.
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

// Abort marks an attempt whose client stopped receiving before the response ended.
func Abort(ctx context.Context) {
	if c := from(ctx); c != nil {
		c.mu.Lock()
		c.aborted = true
		c.mu.Unlock()
	}
}

// Aborted reports whether Abort was called for the attempt.
func Aborted(ctx context.Context) bool {
	c := from(ctx)
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.aborted
}

// Ignore stops capturing for an attempt that carries several responses, whose
// records set their ids explicitly.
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

// AfterFinal calls fn with the attempt's delivered id once the attempt has ended:
// immediately when it already has, or when there is no capture (with ""), and on a
// separate goroutine otherwise.
func AfterFinal(ctx context.Context, fn func(id string)) {
	c := from(ctx)
	if c == nil {
		fn("")
		return
	}
	c.mu.Lock()
	if c.final {
		id := c.id
		c.mu.Unlock()
		fn(id)
		return
	}
	c.waiters = append(c.waiters, fn)
	c.mu.Unlock()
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
	if c.final || c.ignored || c.searched || !supported(format) {
		return
	}
	c.format = format
	if completeFieldLine(c.pending) {
		c.pending = append(c.pending, '\n')
	}
	c.pending = append(c.pending, bytes.ReplaceAll(payload, []byte("\r"), nil)...)
	c.scan(false)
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
	c.final = true
	id, waiters := c.id, c.waiters
	c.waiters, c.pending = nil, nil
	c.mu.Unlock()
	if len(waiters) > 0 {
		go func() {
			for _, waiter := range waiters {
				waiter(id)
			}
		}()
	}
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
		// A response body, or any response.* event, which embeds the response object.
		if gjson.GetBytes(data, "object").String() == "response" {
			id = gjson.GetBytes(data, "id")
		} else if strings.HasPrefix(gjson.GetBytes(data, "type").String(), "response.") {
			id = gjson.GetBytes(data, "response.id")
		}
	case formatOpenAI:
		switch gjson.GetBytes(data, "object").String() {
		case "chat.completion", "chat.completion.chunk":
			id = gjson.GetBytes(data, "id")
		}
	}
	if id.Type != gjson.String {
		return ""
	}
	value := id.String()
	if value == "" || len(value) > maxIDLength {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] <= ' ' || value[i] == 0x7f {
			return ""
		}
	}
	return value
}
