package executor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/responseid"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type responseIDRecordCapture struct {
	tag     string
	records chan usage.Record
}

// HandleUsage runs on the shared usage dispatcher, so it never blocks.
func (c *responseIDRecordCapture) HandleUsage(_ context.Context, record usage.Record) {
	if c.tag == "" || record.UsageTag != c.tag {
		return
	}
	select {
	case c.records <- record:
	default:
	}
}

// captureAttemptRecord runs one attempt under a fresh response id capture, as the
// conductor does, and returns the first usage record it publishes.
func captureAttemptRecord(t *testing.T, run func(ctx context.Context)) usage.Record {
	t.Helper()
	capture := &responseIDRecordCapture{tag: fmt.Sprintf("test:%s:%d", t.Name(), time.Now().UnixNano()), records: make(chan usage.Record, 8)}
	usage.RegisterNamedPlugin("codex-response-id-test", capture)
	t.Cleanup(func() { usage.RegisterNamedPlugin("codex-response-id-test", &responseIDRecordCapture{}) })
	ctx := usage.WithAttribution(responseid.WithCapture(context.Background()), usage.Attribution{Tag: capture.tag})
	run(ctx)
	select {
	case record := <-capture.records:
		return record
	case <-time.After(5 * time.Second):
		t.Fatal("no usage record published")
		return usage.Record{}
	}
}

// A bootstrap overload discards the buffered response.created, so the failed
// attempt must not report an id the client never received.
func TestCodexBootstrapFailoverRecordsNoResponseID(t *testing.T) {
	t.Run("sse", func(t *testing.T) {
		server := codexSSEServer(codexCreatedEvent, codexInProgressEvent, codexOverloadEvent)
		defer server.Close()
		record := captureAttemptRecord(t, func(ctx context.Context) {
			req, opts := codexTestRequest()
			if _, err := NewCodexExecutor(codexBufferingConfig(true)).ExecuteStream(ctx, codexTestAuth(server.URL), req, opts); err == nil {
				t.Fatal("expected the overload to fail the attempt")
			}
		})
		if !record.Failed || record.ResponseID != "" {
			t.Fatalf("record failed=%t response id=%q, want failed with no id", record.Failed, record.ResponseID)
		}
	})
	t.Run("websocket", func(t *testing.T) {
		server := codexWebsocketServer(t, codexCreatedEvent, codexInProgressEvent, codexOverloadEvent)
		defer server.Close()
		record := captureAttemptRecord(t, func(ctx context.Context) {
			req, opts := codexWebsocketRequest()
			if _, err := NewCodexWebsocketsExecutor(codexBufferingConfig(true)).ExecuteStream(ctx, codexTestAuth(server.URL), req, opts); err == nil {
				t.Fatal("expected the overload to fail the attempt")
			}
		})
		if !record.Failed || record.ResponseID != "" {
			t.Fatalf("record failed=%t response id=%q, want failed with no id", record.Failed, record.ResponseID)
		}
	})
}

// Usage is published after the terminal frame reaches the client output, so an id
// that first appears in response.completed is still recorded.
func TestCodexRecordsResponseIDFirstSeenInTerminalFrame(t *testing.T) {
	const completed = `{"type":"response.completed","response":{"id":"resp_terminal","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
	drain := func(t *testing.T, result *cliproxyexecutor.StreamResult, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		if _, errStream := drainChunks(result); errStream != nil {
			t.Fatalf("stream error: %v", errStream)
		}
	}
	t.Run("sse", func(t *testing.T) {
		server := codexSSEServer(codexOutputDeltaEvent, completed)
		defer server.Close()
		record := captureAttemptRecord(t, func(ctx context.Context) {
			req, opts := codexTestRequest()
			result, err := NewCodexExecutor(codexBufferingConfig(false)).ExecuteStream(ctx, codexTestAuth(server.URL), req, opts)
			drain(t, result, err)
		})
		if record.Failed || record.ResponseID != "resp_terminal" {
			t.Fatalf("record failed=%t response id=%q, want resp_terminal", record.Failed, record.ResponseID)
		}
	})
	t.Run("websocket", func(t *testing.T) {
		server := codexWebsocketServer(t, codexOutputDeltaEvent, completed)
		defer server.Close()
		record := captureAttemptRecord(t, func(ctx context.Context) {
			req, opts := codexWebsocketRequest()
			opts.Stream = true
			result, err := NewCodexWebsocketsExecutor(codexBufferingConfig(false)).ExecuteStream(ctx, codexTestAuth(server.URL), req, opts)
			drain(t, result, err)
		})
		if record.Failed || record.ResponseID != "resp_terminal" {
			t.Fatalf("record failed=%t response id=%q, want resp_terminal", record.Failed, record.ResponseID)
		}
	})
}
