// Package usageledger keeps a durable, append-only ledger of usage records for
// requests tagged with X-Usage-Tag, and serves it through the management API.
package usageledger

import (
	"strings"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// timeLayout is UTC RFC 3339 with millisecond precision.
const timeLayout = "2006-01-02T15:04:05.000Z"

// Row is one metered upstream attempt, stored and served in wire contract v1 form.
type Row struct {
	Seq                 uint64  `json:"seq"`
	RequestID           *string `json:"request_id"`
	Tag                 string  `json:"tag"`
	StartedAt           string  `json:"started_at"`
	FinishedAt          string  `json:"finished_at"`
	Provider            *string `json:"provider"`
	Model               *string `json:"model"`
	ResponseModel       *string `json:"response_model"`
	ResponseID          *string `json:"response_id"`
	ServiceTier         *string `json:"service_tier"`
	ResponseServiceTier *string `json:"response_service_tier"`
	AgentID             *string `json:"agent_id"`
	ParentAgentID       *string `json:"parent_agent_id"`
	Failed              bool    `json:"failed"`
	StatusCode          *int    `json:"status_code"`
	Tokens              Tokens  `json:"tokens"`
}

// Tokens is the v2 token breakdown in wire form. input_uncached, cache_read,
// cache_write, output and unclassified do not overlap; output is all output
// tokens, and reasoning is the part of output spent on reasoning.
type Tokens struct {
	Quality       string `json:"quality"`
	InputUncached int64  `json:"input_uncached"`
	CacheRead     int64  `json:"cache_read"`
	CacheWrite    int64  `json:"cache_write"`
	Output        int64  `json:"output"`
	Reasoning     int64  `json:"reasoning"`
	Unclassified  int64  `json:"unclassified"`
}

// Page is the 200 body of GET /v8/management/observability/usage/requests.
type Page struct {
	LedgerID   string `json:"ledger_id"`
	ServerTime string `json:"server_time"`
	OldestSeq  uint64 `json:"oldest_seq"`
	NextCursor uint64 `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
	Requests   []Row  `json:"requests"`
}

// rowFromRecord converts a usage record into an unsequenced row; now stands in
// for a missing start time. endedAt is when the attempt ended; when it is unknown
// the record's latency, measured when usage was reported, is used instead.
func rowFromRecord(record coreusage.Record, now, endedAt time.Time) Row {
	startedAt := record.RequestedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	finishedAt := endedAt
	if finishedAt.IsZero() {
		finishedAt = startedAt.Add(max(record.Latency, 0))
	}
	if finishedAt.Before(startedAt) {
		finishedAt = startedAt
	}
	detail := coreusage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	breakdown := detail.TokenBreakdown
	quality := string(breakdown.Quality)
	if quality == "" {
		quality = string(coreusage.TokenAccountingQualityUnclassified)
	}
	row := Row{
		RequestID:           optional(record.RequestID),
		Tag:                 record.UsageTag,
		StartedAt:           formatTime(startedAt),
		FinishedAt:          formatTime(finishedAt),
		Provider:            optional(record.Provider),
		Model:               optional(record.Model),
		ResponseModel:       optional(record.ResponseModel),
		ResponseID:          optional(record.ResponseID),
		ServiceTier:         optional(record.ServiceTier),
		ResponseServiceTier: optional(record.ResponseServiceTier),
		AgentID:             optional(record.AgentID),
		ParentAgentID:       optional(record.ParentAgentID),
		Failed:              record.Failed,
		Tokens: Tokens{
			Quality:       quality,
			InputUncached: nonNegative(breakdown.Input.UncachedTokens),
			CacheRead:     nonNegative(breakdown.Input.CacheReadTokens),
			CacheWrite:    nonNegative(breakdown.Input.CacheWriteTokens),
			Output:        nonNegative(breakdown.Output.TotalTokens),
			Reasoning:     nonNegative(breakdown.Output.ReasoningTokens),
			Unclassified:  nonNegative(breakdown.UnclassifiedTokens),
		},
	}
	switch {
	case !record.Failed:
		status := 200
		row.StatusCode = &status
	case record.Fail.StatusCode > 0:
		status := record.Fail.StatusCode
		row.StatusCode = &status
	}
	return row
}

func formatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

func optional(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func nonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
