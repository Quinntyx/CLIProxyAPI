package handlers

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/net/context"
)

// modelRouteTarget is one resolved step of a configured model route.
type modelRouteTarget struct {
	// Alias is the client-visible base model id; responses and usage keep it.
	Alias string
	// Provider is the resolved execution provider key.
	Provider string
	// Model is the provider model id, carrying any requested thinking suffix.
	Model  string
	Params map[string]any
	// TierRoute is the tier whose "<alias>:<tier>" route this target belongs
	// to, or "" for a base route target.
	TierRoute string
	funding   coreauth.FundingPass
}

// resolveModelRoute returns the ordered targets for a configured alias. A
// requested speed tier tries the paired "<alias>:<tier>" route's targets
// first, then the base route's. Nested target
// executions, forced-provider executions and Home mode never re-route.
func (h *BaseAPIHandler) resolveModelRoute(modelName string, execOptions modelExecutionOptions) ([]modelRouteTarget, bool) {
	if h == nil || h.Cfg == nil || len(h.Cfg.ModelRoutes) == 0 || execOptions.modelRoute != nil {
		return nil, false
	}
	if strings.TrimSpace(execOptions.ForcedProvider) != "" {
		return nil, false
	}
	if h.AuthManager != nil && h.AuthManager.HomeEnabled() {
		return nil, false
	}
	alias := strings.TrimSpace(modelName)
	suffix := ""
	route, ok := h.Cfg.LookupModelRoute(alias)
	if !ok {
		parsed := thinking.ParseSuffix(alias)
		if !parsed.HasSuffix {
			return nil, false
		}
		route, ok = h.Cfg.LookupModelRoute(parsed.ModelName)
		if !ok {
			return nil, false
		}
		alias = strings.TrimSpace(parsed.ModelName)
		suffix = parsed.RawSuffix
	}
	targets := make([]modelRouteTarget, 0, len(route.Targets))
	tier := execOptions.speedTier.apply
	if tier == "" && (execOptions.speedTier.usage == "" || execOptions.speedTier.usage == "auto") {
		for _, candidate := range []string{servicetier.Free, servicetier.Normal} {
			if paired, found := h.Cfg.LookupModelRoute(servicetier.TierModel(alias, candidate)); found {
				targets = h.appendModelRouteTargets(targets, paired, alias, suffix, candidate)
			}
		}
	} else if tier != "" {
		if tierRoute, okTier := h.Cfg.LookupModelRoute(servicetier.TierModel(alias, tier)); okTier {
			targets = h.appendModelRouteTargets(targets, tierRoute, alias, suffix, tier)
		}
	}
	// The base route serves a request without a tier, a tier without its own
	// route, and a tier route whose targets all failed. Every target owes the
	// tier, so selection skips targets that cannot serve it.
	if tier != servicetier.Free || len(targets) == 0 {
		targets = h.appendModelRouteTargets(targets, route, alias, suffix, "")
	}
	// Decide which targets may be used before attempting any of them. A
	// standard-only subscription must not mask an explicitly requested paid tier.
	var ordered []modelRouteTarget
	included := false
	for _, target := range targets {
		meta := map[string]any{coreexecutor.SpeedTierMetadataKey: target.options(execOptions).speedTier.apply, coreexecutor.ModelRouteParamsMetadataKey: target.Params}
		passes := h.AuthManager.ModelFunding([]string{target.Provider}, target.Model, coreexecutor.Options{Metadata: meta})
		if len(passes) == 0 {
			ordered = append(ordered, target)
			continue
		}
		for _, pass := range passes {
			if target.TierRoute != servicetier.Free {
				included = included || !pass.Paid()
			}
			target.funding = pass
			ordered = append(ordered, target)
		}
	}
	if included {
		ordered = slices.DeleteFunc(ordered, func(t modelRouteTarget) bool { return t.TierRoute != servicetier.Free && t.funding.Paid() })
	}
	if _, managed := h.AuthManager.Selector().(*coreauth.PolicySelector); managed {
		slices.SortStableFunc(ordered, func(a, b modelRouteTarget) int {
			if a.TierRoute == servicetier.Free && b.TierRoute != servicetier.Free {
				return -1
			}
			if b.TierRoute == servicetier.Free && a.TierRoute != servicetier.Free {
				return 1
			}
			return cmp.Compare(a.funding, b.funding)
		})
	}
	targets = ordered
	return targets, len(targets) > 0
}

// appendModelRouteTargets resolves one route's targets under the base alias.
func (h *BaseAPIHandler) appendModelRouteTargets(targets []modelRouteTarget, route config.ModelRoute, alias, suffix, tierRoute string) []modelRouteTarget {
	for _, target := range route.Targets {
		model := target.Model
		if suffix != "" {
			model = fmt.Sprintf("%s(%s)", model, suffix)
		}
		targets = append(targets, modelRouteTarget{
			Alias:     alias,
			Provider:  h.modelRouteProviderKey(target.Provider),
			Model:     model,
			Params:    target.Params,
			TierRoute: tierRoute,
		})
	}
	return targets
}

// modelRouteProviderKey prefers an OpenAI-compatible provider with the
// configured name, then a built-in provider key.
func (h *BaseAPIHandler) modelRouteProviderKey(provider string) string {
	keys := registry.ModelRouteProviderKeys(provider)
	if len(keys) == 0 {
		return ""
	}
	if h != nil && h.AuthManager != nil {
		for _, key := range keys {
			if _, ok := h.AuthManager.Executor(key); ok {
				return key
			}
		}
	}
	return keys[len(keys)-1]
}

func (t *modelRouteTarget) options(execOptions modelExecutionOptions) modelExecutionOptions {
	if t.TierRoute == servicetier.Free {
		execOptions.speedTier = requestSpeedTier{apply: servicetier.Free, usage: servicetier.Free}
	}
	execOptions.ForcedProvider = t.Provider
	execOptions.modelRoute = t
	return execOptions
}

// modelRouteBody removes client tier fields before a routed execution, since
// the executor gets the requested tier and target params through metadata. A
// Codex target keeps a non-tier service_tier such as "flex", which it accepts.
func modelRouteBody(rawJSON []byte, provider string) []byte {
	if provider == "codex" {
		if value := gjson.GetBytes(rawJSON, "service_tier"); value.Exists() && servicetier.FromServiceTier(value.String()) == "" {
			stripped, _ := sjson.DeleteBytes(rawJSON, "speed")
			return stripped
		}
	}
	return servicetier.StripBody(rawJSON)
}

// applyModelRouteMetadata keeps the alias as the requested model and hands the
// target params to executors, which apply them before user payload rules.
func applyModelRouteMetadata(meta map[string]any, route *modelRouteTarget) {
	if route == nil || meta == nil {
		return
	}
	route.funding.Apply(meta)
	meta[coreexecutor.RequestedModelMetadataKey] = route.Alias
	if len(route.Params) > 0 {
		meta[coreexecutor.ModelRouteParamsMetadataKey] = route.Params
	}
}

// modelRouteFailoverAllowed reports whether the next target may be tried.
// Cancellation, interceptor terminations and caller request faults stop the
// route; credential, quota, availability and upstream failures continue it.
func modelRouteFailoverAllowed(ctx context.Context, errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errMsg.DirectResponse {
		return false
	}
	if errMsg.Error != nil && (errors.Is(errMsg.Error, context.Canceled) || errors.Is(errMsg.Error, context.DeadlineExceeded)) {
		return false
	}
	return !clienterror.IsRequestFault(errMsg.StatusCode, errMsg.Error)
}

// A skipped fallback cannot explain why an eligible target failed. Keep
// that failure for the client.
func modelRouteError(previous, current *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if previous != nil && !current.DirectResponse {
		if err, ok := errors.AsType[*coreauth.Error](current.Error); ok && err.Code == "tier_unavailable" {
			return previous
		}
	}
	return current
}

func (h *BaseAPIHandler) executeModelRoute(ctx context.Context, targets []modelRouteTarget, run func(modelRouteTarget) ([]byte, http.Header, *interfaces.ErrorMessage)) ([]byte, http.Header, *interfaces.ErrorMessage) {
	var lastErr *interfaces.ErrorMessage
	for i := range targets {
		logTierRouteFallback(targets, i)
		body, headers, errMsg := run(targets[i])
		if errMsg == nil {
			return rewriteModelRouteResponse(body, targets[i].Alias), headers, nil
		}
		lastErr = modelRouteError(lastErr, errMsg)
		if !modelRouteFailoverAllowed(ctx, errMsg) {
			break
		}
	}
	return nil, nil, lastErr
}

// logTierRouteFallback records that a speed tier's own route failed and the
// request moves on to eligible targets on the base route.
func logTierRouteFallback(targets []modelRouteTarget, i int) {
	if i > 0 && targets[i-1].TierRoute != "" && targets[i].TierRoute == "" {
		log.Infof("model route %s: %s tier route failed, falling back to the base route", targets[i].Alias, targets[i-1].TierRoute)
	}
}

// streamModelRoute tries targets until one yields its first chunk. Once any
// business output has been forwarded, later failures are never retried elsewhere.
func (h *BaseAPIHandler) streamModelRoute(ctx context.Context, targets []modelRouteTarget, run func(modelRouteTarget) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage)) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	var lastErr *interfaces.ErrorMessage
	for i := range targets {
		logTierRouteFallback(targets, i)
		dataChan, headers, errChan := run(targets[i])
		first, firstOK, errMsg, canceled := firstModelRouteStreamItem(ctx, dataChan, errChan)
		if canceled {
			return closedModelRouteStream(nil)
		}
		if errMsg != nil {
			lastErr = modelRouteError(lastErr, errMsg)
			if !modelRouteFailoverAllowed(ctx, errMsg) {
				break
			}
			continue
		}
		return forwardModelRouteStream(ctx, targets[i].Alias, first, firstOK, dataChan, errChan), headers, errChanOrClosed(errChan)
	}
	if lastErr == nil {
		lastErr = &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("model route has no executable target")}
	}
	_, _, errOut := closedModelRouteStream(lastErr)
	return nil, nil, errOut
}

// firstModelRouteStreamItem waits for the first data chunk or terminal error.
// Execution has already bootstrapped the upstream, so this does not add latency.
func firstModelRouteStreamItem(ctx context.Context, dataChan <-chan []byte, errChan <-chan *interfaces.ErrorMessage) ([]byte, bool, *interfaces.ErrorMessage, bool) {
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	for dataChan != nil || errChan != nil {
		select {
		case <-done:
			return nil, false, nil, true
		case chunk, ok := <-dataChan:
			if ok {
				return chunk, true, nil, false
			}
			dataChan = nil
		case errMsg, ok := <-errChan:
			if !ok {
				errChan = nil
				continue
			}
			if errMsg != nil {
				return nil, false, errMsg, false
			}
		}
	}
	return nil, false, nil, false
}

func forwardModelRouteStream(ctx context.Context, alias string, first []byte, firstOK bool, dataChan <-chan []byte, errChan <-chan *interfaces.ErrorMessage) <-chan []byte {
	out := make(chan []byte)
	go func() {
		defer close(out)
		var done <-chan struct{}
		if ctx != nil {
			done = ctx.Done()
		}
		send := func(chunk []byte) bool {
			select {
			case out <- rewriteModelRouteResponse(chunk, alias):
				return true
			case <-done:
				return false
			}
		}
		if firstOK && !send(first) {
			return
		}
		if dataChan == nil {
			return
		}
		for chunk := range dataChan {
			if !send(chunk) {
				return
			}
		}
	}()
	return out
}

func errChanOrClosed(errChan <-chan *interfaces.ErrorMessage) <-chan *interfaces.ErrorMessage {
	if errChan != nil {
		return errChan
	}
	closed := make(chan *interfaces.ErrorMessage)
	close(closed)
	return closed
}

func closedModelRouteStream(errMsg *interfaces.ErrorMessage) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	errChan := make(chan *interfaces.ErrorMessage, 1)
	if errMsg != nil {
		errChan <- errMsg
	}
	close(errChan)
	return nil, nil, errChan
}

var modelRouteResponseModelPaths = []string{"model", "modelVersion", "response.model", "response.modelVersion", "message.model"}

// rewriteModelRouteResponse restores the alias in JSON bodies and SSE data lines.
func rewriteModelRouteResponse(payload []byte, alias string) []byte {
	if alias == "" || len(payload) == 0 {
		return payload
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) > 0 && trimmed[0] == '{' && gjson.ValidBytes(trimmed) {
		return rewriteModelRouteJSON(payload, alias)
	}
	if !bytes.Contains(payload, []byte("data:")) {
		return payload
	}
	lines := bytes.Split(payload, []byte("\n"))
	for i, line := range lines {
		rest, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data := bytes.TrimSpace(rest)
		if len(data) == 0 || data[0] != '{' || !gjson.ValidBytes(data) {
			continue
		}
		lines[i] = append([]byte("data: "), rewriteModelRouteJSON(data, alias)...)
	}
	return bytes.Join(lines, []byte("\n"))
}

func rewriteModelRouteJSON(data []byte, alias string) []byte {
	for _, path := range modelRouteResponseModelPaths {
		if value := gjson.GetBytes(data, path); value.Exists() && value.Type == gjson.String {
			if updated, errSet := sjson.SetBytes(data, path, alias); errSet == nil {
				data = updated
			}
		}
	}
	return data
}
