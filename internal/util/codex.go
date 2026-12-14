package util

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// IsCodexResponsesLiteRequest recognizes the native header and its websocket metadata mirror.
func IsCodexResponsesLiteRequest(body []byte, headers http.Header) bool {
	if strings.EqualFold(strings.TrimSpace(headers.Get("X-OpenAI-Internal-Codex-Responses-Lite")), "true") {
		return true
	}
	value := gjson.GetBytes(body, "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite")
	return value.Type == gjson.True || value.Type == gjson.String && strings.EqualFold(strings.TrimSpace(value.String()), "true")
}

// IsCodexBackendRequest selects the native protocol on the Codex backend
// routes and for Codex gateway profiles sharing the OpenAI-compatible URL.
// The actor marker is a client capability signal, never an access credential.
func IsCodexBackendRequest(path string, headers http.Header) bool {
	switch path {
	case "/backend-api/codex/responses", "/backend-api/codex/responses/compact":
		return true
	case "/v1/responses", "/v1/responses/compact":
		return headers.Get("X-OpenAI-Actor-Authorization") == "cliproxyapi"
	}
	return false
}
