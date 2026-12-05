package helps

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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
// models with fast mode, and drops it on models without, which reject the
// field. Anthropic has one fast tier, so Ultrafast degrades to it. Callers
// invoke it after translation and before user payload rules.
func ApplyClaudeSpeedTier(body []byte, opts cliproxyexecutor.Options, model string) []byte {
	if owedSpeedTier(opts) == "" || len(body) == 0 {
		return body
	}
	body = servicetier.StripBody(body)
	if !registry.ClaudeSupportsFastMode(model) {
		return body
	}
	if updated, errSet := sjson.SetBytes(body, "speed", "fast"); errSet == nil {
		body = updated
	}
	return body
}
