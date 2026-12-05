// Package servicetier holds the canonical speed tiers a request can ask for and
// the two ways clients name them: a model id suffix ("<model>:fast") and body
// fields (OpenAI "service_tier", Anthropic "speed").
package servicetier

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// Fast is the canonical fast tier (OpenAI "priority", Anthropic speed "fast").
	Fast = "fast"
	// Ultrafast is the canonical tier above Fast where an upstream offers one.
	Ultrafast = "ultrafast"
)

// Tiers lists the canonical tiers in the order catalogs present them.
var Tiers = []string{Fast, Ultrafast}

// bodyFields are the request body fields that carry a client tier.
var bodyFields = []string{"service_tier", "speed"}

// SplitModel splits a "<base>:<tier>" model id into its base and canonical tier.
// A thinking suffix such as "(high)" stays on the base. Ids without a tier
// suffix return the input unchanged and an empty tier.
func SplitModel(model string) (string, string) {
	name, thinking := model, ""
	if open := strings.LastIndex(model, "("); open >= 0 && strings.HasSuffix(model, ")") {
		name, thinking = model[:open], model[open:]
	}
	for _, tier := range Tiers {
		if base, ok := strings.CutSuffix(name, ":"+tier); ok && base != "" {
			return base + thinking, tier
		}
	}
	return model, ""
}

// TierModel returns the "<base>:<tier>" model id of a tier.
func TierModel(base, tier string) string {
	return base + ":" + tier
}

// FromBody reads the tier a request body asks for: service_tier per
// FromServiceTier, or Anthropic speed "fast" for Fast.
func FromBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	if tier := FromServiceTier(gjson.GetBytes(body, "service_tier").String()); tier != "" {
		return tier
	}
	if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, "speed").String()), "fast") {
		return Fast
	}
	return ""
}

// FromServiceTier maps a service_tier value to a canonical tier: "fast" and
// "priority" mean Fast and "ultrafast" means Ultrafast. "default", "auto",
// "flex" and anything else mean no speed tier.
func FromServiceTier(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "fast", "priority":
		return Fast
	case "ultrafast":
		return Ultrafast
	}
	return ""
}

// CopyBody copies the client tier fields from src into dst, for request
// adapters that rebuild a body from selected fields.
func CopyBody(dst, src []byte) []byte {
	for _, path := range bodyFields {
		value := gjson.GetBytes(src, path)
		if !value.Exists() {
			continue
		}
		if updated, errSet := sjson.SetRawBytes(dst, path, []byte(value.Raw)); errSet == nil {
			dst = updated
		}
	}
	return dst
}

// StripBody returns the body without the client tier fields. The input is not modified.
func StripBody(body []byte) []byte {
	for _, path := range bodyFields {
		if !gjson.GetBytes(body, path).Exists() {
			continue
		}
		if updated, errDelete := sjson.DeleteBytes(body, path); errDelete == nil {
			body = updated
		}
	}
	return body
}
