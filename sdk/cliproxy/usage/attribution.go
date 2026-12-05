package usage

import (
	"context"
	"net/http"
	"strings"
)

const (
	// UsageTagHeader carries an opaque client tag that selects a request for the
	// request ledger. The proxy strips it at ingress so it never reaches an upstream.
	UsageTagHeader = "X-Usage-Tag"
	// AgentIDHeader and ParentAgentIDHeader are recorded with tagged requests.
	AgentIDHeader       = "X-Claude-Code-Agent-Id"
	ParentAgentIDHeader = "X-Claude-Code-Parent-Agent-Id"

	// MaxAttributionValueLength bounds tags, tag prefixes and agent ids.
	MaxAttributionValueLength = 512
)

// Attribution identifies who a request is accounted to. It is never used for
// routing, auth, session affinity or model selection.
type Attribution struct {
	Tag           string
	AgentID       string
	ParentAgentID string
}

type attributionContextKey struct{}

// ValidAttributionValue reports whether s is 1 to 512 characters drawn from
// [A-Za-z0-9._:~%/+=-].
func ValidAttributionValue(s string) bool {
	if len(s) == 0 || len(s) > MaxAttributionValueLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("._:~%/+=-", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// AttributionFromHeaders reads the usage tag and Claude Code agent headers. A
// header counts only when it is sent exactly once with a valid value; the agent
// value "main" counts as absent.
func AttributionFromHeaders(headers http.Header) Attribution {
	agentID := singleHeaderValue(headers, AgentIDHeader)
	parentAgentID := singleHeaderValue(headers, ParentAgentIDHeader)
	if agentID == "main" {
		agentID = ""
	}
	if parentAgentID == "main" {
		parentAgentID = ""
	}
	return Attribution{
		Tag:           singleHeaderValue(headers, UsageTagHeader),
		AgentID:       agentID,
		ParentAgentID: parentAgentID,
	}
}

// StripUsageTag removes every spelling of the usage tag header.
func StripUsageTag(headers http.Header) {
	for key := range headers {
		if strings.EqualFold(key, UsageTagHeader) {
			delete(headers, key)
		}
	}
}

func singleHeaderValue(headers http.Header, name string) string {
	var values []string
	for key, v := range headers {
		if strings.EqualFold(key, name) {
			values = append(values, v...)
		}
	}
	if len(values) != 1 || !ValidAttributionValue(values[0]) {
		return ""
	}
	return values[0]
}

// WithAttribution stores request attribution in ctx.
func WithAttribution(ctx context.Context, attribution Attribution) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, attributionContextKey{}, attribution)
}

// AttributionFromContext returns the request attribution stored in ctx.
func AttributionFromContext(ctx context.Context) Attribution {
	if ctx == nil {
		return Attribution{}
	}
	attribution, _ := ctx.Value(attributionContextKey{}).(Attribution)
	return attribution
}
