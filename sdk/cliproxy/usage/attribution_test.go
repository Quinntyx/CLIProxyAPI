package usage

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/responseid"
)

func TestValidAttributionValue(t *testing.T) {
	for value, want := range map[string]bool{
		"t3:1:env-uuid:claudeAgent:claudeAgent:thread%3Aid": true,
		"a._:~%/+=-Z9":           true,
		strings.Repeat("a", 512): true,
		"":                       false,
		strings.Repeat("a", 513): false,
		"has space":              false,
		"comma,separated":        false,
		"quote\"":                false,
		"té":                     false,
	} {
		if got := ValidAttributionValue(value); got != want {
			t.Errorf("ValidAttributionValue(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestAttributionFromHeaders(t *testing.T) {
	headers := http.Header{}
	headers.Set(UsageTagHeader, "t3:1:x")
	headers.Set(AgentIDHeader, "agent-7")
	headers.Set(ParentAgentIDHeader, "main")
	got := AttributionFromHeaders(headers)
	if got != (Attribution{Tag: "t3:1:x", AgentID: "agent-7"}) {
		t.Fatalf("attribution = %+v", got)
	}

	repeated := http.Header{}
	repeated.Add(UsageTagHeader, "a")
	repeated.Add(UsageTagHeader, "b")
	repeated["x-claude-code-agent-id"] = []string{"lowercase-key"}
	if got = AttributionFromHeaders(repeated); got != (Attribution{AgentID: "lowercase-key"}) {
		t.Fatalf("repeated tag must be untracked: %+v", got)
	}

	invalid := http.Header{UsageTagHeader: {"bad value"}, AgentIDHeader: {"main"}}
	if got = AttributionFromHeaders(invalid); got != (Attribution{}) {
		t.Fatalf("invalid attribution = %+v", got)
	}
}

func TestStripUsageTagRemovesEverySpelling(t *testing.T) {
	headers := http.Header{UsageTagHeader: {"a"}, "x-usage-tag": {"b"}, AgentIDHeader: {"kept"}}
	StripUsageTag(headers)
	if len(headers) != 1 || headers.Get(AgentIDHeader) != "kept" {
		t.Fatalf("headers after strip = %v", headers)
	}
}

type capturePlugin chan Record

func (c capturePlugin) HandleUsage(_ context.Context, record Record) { c <- record }

func TestPublishFillsAttributionFromContext(t *testing.T) {
	manager := NewManager(1)
	captured := make(capturePlugin, 2)
	manager.Register(captured)
	t.Cleanup(manager.Stop)

	ctx := WithAttribution(context.Background(), Attribution{Tag: "t3:1:x", AgentID: "a", ParentAgentID: "p"})
	manager.Publish(ctx, Record{Model: "m"})
	manager.Publish(ctx, Record{Model: "explicit", UsageTag: "own"})
	for _, want := range []Record{{UsageTag: "t3:1:x", AgentID: "a", ParentAgentID: "p"}, {UsageTag: "own"}} {
		select {
		case got := <-captured:
			if got.UsageTag != want.UsageTag || got.AgentID != want.AgentID || got.ParentAgentID != want.ParentAgentID {
				t.Fatalf("record attribution = %q/%q/%q, want %+v", got.UsageTag, got.AgentID, got.ParentAgentID, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("record not delivered")
		}
	}
}

func TestPublishHoldsRecordsUntilTheAttemptEnds(t *testing.T) {
	manager := NewManager(1)
	captured := make(capturePlugin, 2)
	manager.Register(captured)
	t.Cleanup(manager.Stop)

	attempt := responseid.WithCapture(context.Background())
	manager.Publish(attempt, Record{Model: "held"})
	select {
	case got := <-captured:
		t.Fatalf("record delivered before its attempt ended: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	responseid.Deliver(attempt, "claude", []byte(`{"id":"msg_held","type":"message"}`))
	responseid.Finish(attempt)
	select {
	case got := <-captured:
		if got.ResponseID != "msg_held" {
			t.Fatalf("held record response id = %q", got.ResponseID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held record not delivered")
	}
}
