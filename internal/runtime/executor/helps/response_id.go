package helps

import (
	"bytes"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// maxResponseIDLength bounds an upstream-controlled id before it reaches usage records.
const maxResponseIDLength = 256

// ObserveClientResponseID records the response id carried by payload, which must be
// a frame or body exactly as sent to the client in the client's response format.
// The first id wins; formats without a known id field are ignored.
func (r *UsageReporter) ObserveClientResponseID(format sdktranslator.Format, payload []byte) {
	if r == nil || r.responseIDSet.Load() {
		return
	}
	id := extractClientResponseID(format, payload)
	if id == "" {
		return
	}
	r.responseIDMu.Lock()
	if r.responseID == "" {
		r.responseID = id
	}
	r.responseIDMu.Unlock()
	r.responseIDSet.Store(true)
}

// ResponseID returns the client-visible response id, or "" when none was observed.
func (r *UsageReporter) ResponseID() string {
	if r == nil {
		return ""
	}
	r.responseIDMu.Lock()
	defer r.responseIDMu.Unlock()
	return r.responseID
}

// extractClientResponseID reads the response id from a JSON body or from SSE text
// that may hold several lines.
func extractClientResponseID(format sdktranslator.Format, payload []byte) string {
	switch format {
	case sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI:
	default:
		return ""
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) > 0 && trimmed[0] == '{' && gjson.ValidBytes(trimmed) {
		return responseIDFromJSON(format, trimmed)
	}
	for len(trimmed) > 0 {
		line := trimmed
		if i := bytes.IndexByte(trimmed, '\n'); i >= 0 {
			line, trimmed = trimmed[:i], trimmed[i+1:]
		} else {
			trimmed = nil
		}
		if data := jsonPayload(line); data != nil && gjson.ValidBytes(data) {
			if id := responseIDFromJSON(format, data); id != "" {
				return id
			}
		}
	}
	return ""
}

func responseIDFromJSON(format sdktranslator.Format, data []byte) string {
	var id gjson.Result
	switch format {
	case sdktranslator.FormatClaude:
		switch gjson.GetBytes(data, "type").String() {
		case "message_start":
			id = gjson.GetBytes(data, "message.id")
		case "message":
			id = gjson.GetBytes(data, "id")
		}
	case sdktranslator.FormatOpenAIResponse:
		if gjson.GetBytes(data, "object").String() == "response" {
			id = gjson.GetBytes(data, "id")
		} else if gjson.GetBytes(data, "response.object").String() == "response" || gjson.GetBytes(data, "type").String() == "response.created" {
			id = gjson.GetBytes(data, "response.id")
		}
	case sdktranslator.FormatOpenAI:
		switch gjson.GetBytes(data, "object").String() {
		case "chat.completion", "chat.completion.chunk":
			id = gjson.GetBytes(data, "id")
		}
	}
	return validResponseID(id)
}

func validResponseID(id gjson.Result) string {
	if id.Type != gjson.String {
		return ""
	}
	value := id.String()
	if value == "" || len(value) > maxResponseIDLength {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] <= ' ' || value[i] == 0x7f {
			return ""
		}
	}
	return value
}
