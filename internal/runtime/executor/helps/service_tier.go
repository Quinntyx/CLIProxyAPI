package helps

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/sjson"
)

// SpeedTierForm is how an upstream expects a speed tier in its request body.
type SpeedTierForm int

const (
	// SpeedTierUnsupported upstreams get no tier fields at all.
	SpeedTierUnsupported SpeedTierForm = iota
	// SpeedTierCodex upstreams take service_tier "priority" or "ultrafast".
	SpeedTierCodex
	// SpeedTierClaude upstreams take speed "fast" and no service_tier.
	SpeedTierClaude
)

// ApplyRequestSpeedTier writes the request's canonical speed tier in the
// upstream's own form, replacing whatever tier fields translation carried over.
// It does nothing when no tier is owed upstream. Callers invoke it after
// translation and before route params and user payload rules.
func ApplyRequestSpeedTier(body []byte, opts cliproxyexecutor.Options, form SpeedTierForm) []byte {
	tier, _ := opts.Metadata[cliproxyexecutor.SpeedTierMetadataKey].(string)
	if tier == "" || len(body) == 0 {
		return body
	}
	body = servicetier.StripBody(body)
	path, value := "", ""
	switch form {
	case SpeedTierCodex:
		path, value = "service_tier", "priority"
		if tier == servicetier.Ultrafast {
			value = servicetier.Ultrafast
		}
	case SpeedTierClaude:
		// Anthropic has a single fast tier, so Ultrafast degrades to it.
		path, value = "speed", "fast"
	default:
		return body
	}
	if updated, errSet := sjson.SetBytes(body, path, value); errSet == nil {
		body = updated
	}
	return body
}
