package helps

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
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
	if tier == servicetier.Normal || tier == servicetier.Free {
		return body
	}
	if updated, errSet := sjson.SetBytes(body, "service_tier", registry.CodexServiceTier(model, tier)); errSet == nil {
		body = updated
	}
	return body
}

// ApplyClaudeSpeedTier reconciles the translated body with the request's
// tier. With a tier owed, the body's tier fields give way to it: speed "fast"
// on models Anthropic documents with fast mode (Ultrafast degrades to that
// single fast tier), and on other models only a speed field a native Messages
// client sent itself, for the upstream to judge. Without one, a native
// Messages body goes out as sent, and a translated body loses a service_tier
// Anthropic does not accept (fast, priority, flex, default, ...). Callers
// invoke it after translation and before user payload rules.
func ApplyClaudeSpeedTier(body []byte, opts cliproxyexecutor.Options, model string) []byte {
	if len(body) == 0 {
		return body
	}
	if owedSpeedTier(opts) == "" {
		if claudeNativeSource(opts) {
			return body
		}
		return dropForeignClaudeServiceTier(body)
	}
	body = servicetier.StripBody(body)
	if tier := owedSpeedTier(opts); tier == servicetier.Normal || tier == servicetier.Free {
		return body
	}
	if !registry.ClaudeSupportsFastMode(model) && !claudeClientSentSpeed(opts) {
		return body
	}
	if updated, errSet := sjson.SetBytes(body, "speed", "fast"); errSet == nil {
		body = updated
	}
	return body
}

// DropClaudeSpeedTier prepares a Claude token count request: the count is the
// same at every speed, so an owed tier leaves no tier fields behind.
func DropClaudeSpeedTier(body []byte, opts cliproxyexecutor.Options) []byte {
	if owedSpeedTier(opts) == "" {
		if claudeNativeSource(opts) {
			return body
		}
		return dropForeignClaudeServiceTier(body)
	}
	return servicetier.StripBody(body)
}

func claudeNativeSource(opts cliproxyexecutor.Options) bool {
	return opts.SourceFormat == sdktranslator.FormatClaude
}

// claudeClientSentSpeed reports whether a native Messages client sent speed
// "fast" itself.
func claudeClientSentSpeed(opts cliproxyexecutor.Options) bool {
	return claudeNativeSource(opts) && gjson.GetBytes(opts.OriginalRequest, "speed").String() == "fast"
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
