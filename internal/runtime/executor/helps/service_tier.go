package helps

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// owedSpeedTier returns the canonical tier the executor still has to express.
func owedSpeedTier(opts cliproxyexecutor.Options) string {
	tier, _ := opts.Metadata[cliproxyexecutor.SpeedTierMetadataKey].(string)
	return tier
}

// ApplyCodexSpeedTier writes an owed speed tier as Codex service_tier,
// replacing whatever tier fields translation carried over. Callers invoke it
// after translation and before user payload rules.
func ApplyCodexSpeedTier(body []byte, opts cliproxyexecutor.Options, model string) []byte {
	tier := owedSpeedTier(opts)
	if tier == "" || len(body) == 0 {
		return body
	}
	body = servicetier.StripBody(body)
	if updated, errSet := sjson.SetBytes(body, "service_tier", registry.CodexServiceTier(model, tier)); errSet == nil {
		body = updated
	}
	return body
}

// ApplyClaudeSpeedTier writes an owed speed tier as Anthropic speed "fast" on
// models Anthropic documents with fast mode; Ultrafast degrades to that single
// fast tier. On other models it adds nothing and leaves a speed field the
// client sent itself for the upstream to judge. A service_tier value Anthropic
// does not accept (fast, priority, flex, default, ...) is always removed.
// Callers invoke it after translation and before user payload rules.
func ApplyClaudeSpeedTier(body []byte, opts cliproxyexecutor.Options, model string) []byte {
	body = dropForeignClaudeServiceTier(body)
	if owedSpeedTier(opts) == "" || len(body) == 0 || !registry.ClaudeSupportsFastMode(model) {
		return body
	}
	if updated, errSet := sjson.SetBytes(body, "speed", "fast"); errSet == nil {
		body = updated
	}
	return body
}

// DropClaudeSpeedTier prepares a Claude token count request: the count is the
// same at every speed, so an owed tier leaves no speed field, and a service_tier
// Anthropic does not accept is removed.
func DropClaudeSpeedTier(body []byte, opts cliproxyexecutor.Options) []byte {
	body = dropForeignClaudeServiceTier(body)
	if owedSpeedTier(opts) == "" {
		return body
	}
	return servicetier.StripBody(body)
}

// dropForeignClaudeServiceTier keeps only the service_tier values the
// Messages API accepts ("auto", "standard_only").
func dropForeignClaudeServiceTier(body []byte) []byte {
	value := gjson.GetBytes(body, "service_tier")
	if !value.Exists() {
		return body
	}
	switch value.String() {
	case "auto", "standard_only":
		return body
	}
	if updated, errDelete := sjson.DeleteBytes(body, "service_tier"); errDelete == nil {
		body = updated
	}
	return body
}

// WithWebsocketTurn returns a copy of the execution metadata carrying a
// follow-up websocket turn's own tier and usage label.
func WithWebsocketTurn(metadata map[string]any, turn *cliproxyexecutor.WebsocketTurn) map[string]any {
	out := make(map[string]any, len(metadata)+1)
	for key, value := range metadata {
		out[key] = value
	}
	if turn.SpeedTier == "" {
		delete(out, cliproxyexecutor.SpeedTierMetadataKey)
	} else {
		out[cliproxyexecutor.SpeedTierMetadataKey] = turn.SpeedTier
	}
	if turn.ServiceTier != "" {
		out[cliproxyexecutor.ServiceTierMetadataKey] = turn.ServiceTier
	}
	return out
}
