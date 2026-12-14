package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// IsNativeCodexRequest checks the client dialect for use inside Codex executors.
func IsNativeCodexRequest(body []byte, opts cliproxyexecutor.Options) bool {
	return codexResponseFormats(opts) && (util.IsCodexBackendRequest(PayloadRequestPath(opts), opts.Headers) || util.IsCodexResponsesLiteRequest(body, opts.Headers))
}

func codexResponseFormats(opts cliproxyexecutor.Options) bool {
	for _, format := range []sdktranslator.Format{opts.SourceFormat, cliproxyexecutor.ResponseFormatOrSource(opts)} {
		name := strings.TrimSpace(format.String())
		if !strings.EqualFold(name, sdktranslator.FormatCodex.String()) && !strings.EqualFold(name, sdktranslator.FormatOpenAIResponse.String()) {
			return false
		}
	}
	return true
}

// UseCodexBackendPayload keeps explicit thinking suffixes on the canonical
// thinking pipeline and translated requests on their compatibility path.
func UseCodexBackendPayload(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return util.IsCodexBackendRequest(PayloadRequestPath(opts), opts.Headers) &&
		codexResponseFormats(opts) && !thinking.ParseSuffix(req.Model).HasSuffix
}

// NativeCodexPayload keeps the client's Responses dialect intact on the Codex
// backend routes. Resolve routing before applying the operator's payload rules.
func NativeCodexPayload(cfg *config.Config, executor, model, protocol string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) []byte {
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	body := SetStringIfDifferent(req.Payload, "model", model)
	body = ApplyCodexSpeedTier(body, opts, model)
	finalize := NewPayloadFinalizer(cfg, executor, model, protocol, "", original, req, opts)
	return finalize(body)
}
