package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usageledger"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	ledgerTestClaudeModel = "claude-ledger-e2e"
	ledgerTestCodexModel  = "gpt-ledger-e2e"
	ledgerTestTag         = "t3:1:env-uuid:claudeAgent:claudeAgent:thread%3Aid"
	ledgerTestKey         = "ledger-management-key"
	// ledgerOverloadedCodexKey selects an upstream that rejects every stream at bootstrap.
	ledgerOverloadedCodexKey = "overloaded-codex-key"
)

// ledgerUpstream is a fake Anthropic and Codex upstream that remembers every
// request header it received.
type ledgerUpstream struct {
	mu      sync.Mutex
	headers []http.Header
}

func (u *ledgerUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.headers = append(u.headers, r.Header.Clone())
	u.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	stream := strings.Contains(string(body), `"stream":true`)
	switch {
	case strings.HasSuffix(r.URL.Path, "/messages") && stream && strings.Contains(string(body), "hold-open"):
		// Deliver message_start, then stall until the proxy gives up on the request.
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_e2e_hold\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\""+ledgerTestClaudeModel+"\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	case strings.HasSuffix(r.URL.Path, "/messages") && stream && strings.Contains(string(body), "split-data"):
		// SSE allows one event's data over several lines; the client joins them.
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\ndata: \"message\":{\"id\":\"msg_e2e_split\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\""+ledgerTestClaudeModel+"\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	case strings.HasSuffix(r.URL.Path, "/messages") && stream:
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"type":"message_start","message":{"id":"msg_e2e_stream","type":"message","role":"assistant","model":"` + ledgerTestClaudeModel + `","content":[],"usage":{"input_tokens":11,"cache_read_input_tokens":5,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
			`{"type":"message_stop"}`,
		} {
			eventType := strings.SplitN(strings.TrimPrefix(event, `{"type":"`), `"`, 2)[0]
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, event)
		}
	case strings.HasSuffix(r.URL.Path, "/messages"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_e2e_json","type":"message","role":"assistant","model":"` + ledgerTestClaudeModel + `","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":2}}`))
	case strings.HasSuffix(r.URL.Path, "/responses") && r.Header.Get("Authorization") == "Bearer "+ledgerOverloadedCodexKey:
		// A capacity rejection inside an HTTP 200 stream, after a response.created the client never sees.
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_discarded\",\"object\":\"response\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"Our servers are currently overloaded.\"},\"sequence_number\":2}\n\n")
	case strings.HasSuffix(r.URL.Path, "/responses"):
		w.Header().Set("Content-Type", "text/event-stream")
		created := `{"type":"response.created","response":{"id":"resp_e2e","object":"response","status":"in_progress","model":"` + ledgerTestCodexModel + `","output":[]}}`
		completed := `{"type":"response.completed","response":{"id":"resp_e2e","object":"response","status":"completed","model":"` + ledgerTestCodexModel + `","output":[],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`
		_, _ = fmt.Fprintf(w, "event: response.created\ndata: %s\n\nevent: response.completed\ndata: %s\n\n", created, completed)
	default:
		http.NotFound(w, r)
	}
}

func (u *ledgerUpstream) received() []http.Header {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]http.Header(nil), u.headers...)
}

// newLedgerTestServer starts a proxy over the fake upstream. With overloadedCodex,
// a preferred Codex credential rejects every stream at bootstrap.
func newLedgerTestServer(t *testing.T, enabled bool, overloadedCodex ...bool) (*httptest.Server, *ledgerUpstream) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	upstream := &ledgerUpstream{}
	upstreamServer := httptest.NewServer(upstream)
	t.Cleanup(upstreamServer.Close)

	tmp := t.TempDir()
	t.Setenv("WRITABLE_PATH", "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	cfg := &proxyconfig.Config{
		SDKConfig:        sdkconfig.SDKConfig{APIKeys: []string{"client-key"}},
		AuthDir:          filepath.Join(tmp, "auth"),
		RemoteManagement: proxyconfig.RemoteManagement{SecretKey: ledgerTestKey},
		RequestLedger:    proxyconfig.RequestLedgerConfig{Enabled: enabled},
		Codex:            proxyconfig.CodexConfig{StreamBootstrapBuffering: true},
	}
	if err := os.MkdirAll(cfg.AuthDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manager := auth.NewManager(nil, &auth.RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
	manager.RegisterExecutor(runtimeexecutor.NewCodexExecutor(cfg))
	reg := registry.GetGlobalRegistry()
	// Custom header rules copy client headers upstream; they would leak an unstripped tag.
	forwardTag := func(attrs map[string]string) map[string]string {
		attrs["header:X-Usage-Tag"] = "$X-Usage-Tag"
		attrs["header:X-Echo-Tag"] = "$X-Usage-Tag"
		// The agent headers are recorded but stay on the request.
		attrs["header:X-Echo-Agent"] = "$X-Claude-Code-Agent-Id"
		return attrs
	}
	auths := []*auth.Auth{
		{ID: "ledger-claude", Provider: "claude", Status: auth.StatusActive, Attributes: forwardTag(map[string]string{"api_key": "upstream-claude-key", "base_url": upstreamServer.URL})},
		{ID: "ledger-codex", Provider: "codex", Status: auth.StatusActive, Attributes: forwardTag(map[string]string{"api_key": "upstream-codex-key", "base_url": upstreamServer.URL})},
	}
	if len(overloadedCodex) > 0 && overloadedCodex[0] {
		auths = append(auths, &auth.Auth{ID: "ledger-codex-overloaded", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": ledgerOverloadedCodexKey, "base_url": upstreamServer.URL, "priority": "10"}})
	}
	for _, a := range auths {
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		model := ledgerTestClaudeModel
		if a.Provider == "codex" {
			model = ledgerTestCodexModel
		}
		id := a.ID
		reg.RegisterClient(id, a.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}

	server := NewServer(cfg, manager, sdkaccess.NewManager(), filepath.Join(tmp, "config.yaml"), WithLocalManagementPassword(ledgerTestKey))
	t.Cleanup(func() { usageledger.Configure(nil) })
	proxy := httptest.NewServer(server.engine)
	t.Cleanup(proxy.Close)
	return proxy, upstream
}

func postClaudeMessage(t *testing.T, proxy *httptest.Server, stream bool) {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`, ledgerTestClaudeModel, stream)
	req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Usage-Tag", ledgerTestTag)
	req.Header.Set("X-Claude-Code-Agent-Id", "agent-e2e")
	// "main" means no parent; the streaming call names a real one.
	parent := "main"
	if stream {
		parent = "parent-e2e"
	}
	req.Header.Set("X-Claude-Code-Parent-Agent-Id", parent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/messages stream=%t: %d %s", stream, resp.StatusCode, payload)
	}
	want := "msg_e2e_json"
	if stream {
		want = "msg_e2e_stream"
	}
	if !strings.Contains(string(payload), want) {
		t.Fatalf("client did not receive %s: %s", want, payload)
	}
}

func runResponsesWebsocket(t *testing.T, proxy *httptest.Server) {
	t.Helper()
	headers := http.Header{}
	headers.Set("Authorization", "Bearer client-key")
	headers.Set("X-Usage-Tag", ledgerTestTag)
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxy.URL, "http")+"/v1/responses", headers)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial responses websocket: %v (status %d)", err, status)
	}
	defer func() { _ = conn.Close() }()
	request := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`, ledgerTestCodexModel)
	if err = conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
		t.Fatal(err)
	}
	if err = conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, frame, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read websocket frame: %v", errRead)
		}
		if strings.Contains(string(frame), `"response.completed"`) {
			return
		}
		if strings.Contains(string(frame), `"error"`) {
			t.Fatalf("websocket error frame: %s", frame)
		}
	}
}

func getLedgerPage(t *testing.T, proxy *httptest.Server, query, key string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, proxy.URL+"/v8/management/observability/usage/requests"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func waitForLedgerRows(t *testing.T, proxy *httptest.Server, want int) usageledger.Page {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, body := getLedgerPage(t, proxy, "", ledgerTestKey)
		if status != http.StatusOK {
			t.Fatalf("ledger read: %d %s", status, body)
		}
		var page usageledger.Page
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatalf("decode ledger page: %v: %s", err, body)
		}
		if len(page.Requests) >= want || time.Now().After(deadline) {
			return page
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestUsageTagIsStrippedAndLedgerRecordsClientResponseIDs(t *testing.T) {
	proxy, upstream := newLedgerTestServer(t, true)

	postClaudeMessage(t, proxy, false)
	postClaudeMessage(t, proxy, true)
	runResponsesWebsocket(t, proxy)

	received := upstream.received()
	if len(received) != 3 {
		t.Fatalf("upstream requests = %d, want 3", len(received))
	}
	for i, headers := range received {
		for key, values := range headers {
			if strings.EqualFold(key, "X-Usage-Tag") || strings.Contains(strings.Join(values, ","), ledgerTestTag) {
				t.Errorf("upstream request %d received the usage tag in %s", i, key)
			}
		}
		if i < 2 && headers.Get("X-Echo-Agent") != "agent-e2e" {
			t.Errorf("upstream request %d: agent id header did not survive ingress: %q", i, headers.Get("X-Echo-Agent"))
		}
	}

	page := waitForLedgerRows(t, proxy, 3)
	if len(page.Requests) != 3 {
		t.Fatalf("ledger rows = %d, want 3: %+v", len(page.Requests), page.Requests)
	}
	responseIDs := map[string]bool{}
	for i, row := range page.Requests {
		if row.Seq != uint64(i+1) || row.Tag != ledgerTestTag || row.ResponseID == nil || row.Failed {
			t.Fatalf("row %d = %+v", i, row)
		}
		responseIDs[*row.ResponseID] = true
		if *row.Provider == "claude" && (row.AgentID == nil || *row.AgentID != "agent-e2e") {
			t.Fatalf("claude row lost agent id: %+v", row)
		}
		switch *row.ResponseID {
		case "msg_e2e_json":
			if row.ParentAgentID != nil {
				t.Fatalf("parent \"main\" recorded as %q", *row.ParentAgentID)
			}
		case "msg_e2e_stream":
			if row.ParentAgentID == nil || *row.ParentAgentID != "parent-e2e" {
				t.Fatalf("stream row parent agent id = %v", row.ParentAgentID)
			}
		}
	}
	for _, id := range []string{"msg_e2e_json", "msg_e2e_stream", "resp_e2e"} {
		if !responseIDs[id] {
			t.Fatalf("response ids = %v, missing %s", responseIDs, id)
		}
	}

	// Reading is non-consuming and pages by seq.
	status, body := getLedgerPage(t, proxy, "?after=1&limit=1&tag_prefix=t3:1:", ledgerTestKey)
	var second usageledger.Page
	if err := json.Unmarshal(body, &second); err != nil || status != http.StatusOK {
		t.Fatalf("paged read: %d %s", status, body)
	}
	if len(second.Requests) != 1 || second.Requests[0].Seq != 2 || second.NextCursor != 2 || !second.HasMore || second.OldestSeq != 1 {
		t.Fatalf("paged read = %s", body)
	}
}

func TestUntaggedRequestsAreNotRecorded(t *testing.T) {
	proxy, _ := newLedgerTestServer(t, true)
	body := fmt.Sprintf(`{"model":%q,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, ledgerTestClaudeModel)
	for _, tag := range []string{"", "has space"} {
		req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/messages", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer client-key")
		if tag != "" {
			req.Header.Set("X-Usage-Tag", tag)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("untagged request failed: %d", resp.StatusCode)
		}
	}
	postClaudeMessage(t, proxy, false)
	page := waitForLedgerRows(t, proxy, 1)
	// The tagged request is the only row, so the invalid and missing tags were never stored.
	if len(page.Requests) != 1 || *page.Requests[0].ResponseID != "msg_e2e_json" {
		t.Fatalf("ledger rows = %+v", page.Requests)
	}
}

func TestUsageRequestsEndpointErrors(t *testing.T) {
	proxy, _ := newLedgerTestServer(t, true)
	if status, _ := getLedgerPage(t, proxy, "", ""); status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Fatalf("missing key: status %d", status)
	}
	if status, _ := getLedgerPage(t, proxy, "", "wrong-key"); status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Fatalf("wrong key: status %d", status)
	}
	for _, query := range []string{
		"?after=-1", "?after=abc", "?after=", "?after=1&after=2", "?after=18446744073709551616",
		"?limit=0", "?limit=1001", "?limit=+5", "?limit=x", "?limit=1&limit=2",
		"?tag_prefix=", "?tag_prefix=a%20b", "?tag_prefix=" + strings.Repeat("a", 513), "?tag_prefix=a&tag_prefix=b",
		"?tag_prefix=%zz", "?after=12&after=%zz", "?after=1;limit=5",
	} {
		status, body := getLedgerPage(t, proxy, query, ledgerTestKey)
		if status != http.StatusBadRequest || string(body) != `{"error":"invalid_query"}` {
			t.Errorf("%s: %d %s", query, status, body)
		}
	}
	if status, body := getLedgerPage(t, proxy, "?after=0&limit=1000&tag_prefix=t3:1:&unknown=1", ledgerTestKey); status != http.StatusOK {
		t.Fatalf("valid query: %d %s", status, body)
	}
}

func TestUsageRequestsEndpointDisabled(t *testing.T) {
	proxy, _ := newLedgerTestServer(t, false)
	fixture, err := os.ReadFile(filepath.Join("..", "usageledger", "testdata", "contract_v1_disabled.json"))
	if err != nil {
		t.Fatal(err)
	}
	status, body := getLedgerPage(t, proxy, "?after=0", ledgerTestKey)
	if status != http.StatusServiceUnavailable || string(body) != string(fixture) {
		t.Fatalf("disabled: %d %s", status, body)
	}
}

// On translated paths the recorded id must be the one in the translated body the
// client receives, not the upstream id.
func TestLedgerRecordsTranslatedResponseIDs(t *testing.T) {
	proxy, _ := newLedgerTestServer(t, true)
	clientIDs := map[string]bool{}
	for _, call := range []struct {
		path, body, idPattern string
	}{
		{"/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, ledgerTestClaudeModel), `"id":"`},
		{"/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, ledgerTestClaudeModel), `"id":"`},
		{"/v1/messages", fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, ledgerTestCodexModel), `"message":{"id":"`},
	} {
		req, err := http.NewRequest(http.MethodPost, proxy.URL+call.path, strings.NewReader(call.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer client-key")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Usage-Tag", ledgerTestTag)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s: %d %s", call.path, resp.StatusCode, payload)
		}
		_, rest, found := strings.Cut(string(payload), call.idPattern)
		id, _, _ := strings.Cut(rest, `"`)
		if !found || id == "" {
			t.Fatalf("POST %s: no response id in %s", call.path, payload)
		}
		clientIDs[id] = true
	}

	page := waitForLedgerRows(t, proxy, 3)
	if len(page.Requests) != 3 {
		t.Fatalf("ledger rows = %d, want 3", len(page.Requests))
	}
	for _, row := range page.Requests {
		if row.ResponseID == nil || !clientIDs[*row.ResponseID] {
			t.Fatalf("row response id %v not among the ids the client received %v", row.ResponseID, clientIDs)
		}
	}
}

// A successful Anthropic /v1/messages passthrough row must carry the message id the
// client received, so it can be linked to the turn that received it.
func TestClaudeMessagesPassthroughRecordsDeliveredMessageID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stream  bool
		content string
	}{
		{"non-streaming", false, "hi"},
		{"streaming", true, "hi"},
		{"streaming with split data lines", true, "split-data"},
	} {
		stream := tc.stream
		t.Run(tc.name, func(t *testing.T) {
			proxy, _ := newLedgerTestServer(t, true)
			body := fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":%t,"messages":[{"role":"user","content":%q}]}`, ledgerTestClaudeModel, stream, tc.content)
			req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/messages", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer client-key")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Usage-Tag", ledgerTestTag)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			payload, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST /v1/messages: %d %s", resp.StatusCode, payload)
			}
			delivered := deliveredClaudeMessageID(t, payload, stream)

			page := waitForLedgerRows(t, proxy, 1)
			if len(page.Requests) != 1 {
				t.Fatalf("ledger rows = %d, want 1", len(page.Requests))
			}
			row := page.Requests[0]
			if row.Failed || row.ResponseID == nil || *row.ResponseID != delivered {
				t.Fatalf("row failed=%t response_id=%v, want %q", row.Failed, row.ResponseID, delivered)
			}
		})
	}
}

// deliveredClaudeMessageID reads message.id from the client's message_start event
// or the id of its JSON body.
func deliveredClaudeMessageID(t *testing.T, payload []byte, stream bool) string {
	t.Helper()
	if !stream {
		var message struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal(payload, &message); err != nil || message.Type != "message" || message.ID == "" {
			t.Fatalf("client body is not a message: %s", payload)
		}
		return message.ID
	}
	for _, block := range strings.Split(string(payload), "\n\n") {
		var data []string
		for _, line := range strings.Split(block, "\n") {
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(value, " "))
			}
		}
		var event struct {
			Type    string `json:"type"`
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(strings.Join(data, "\n")), &event) == nil && event.Type == "message_start" && event.Message.ID != "" {
			return event.Message.ID
		}
	}
	t.Fatalf("client stream has no message_start id: %s", payload)
	return ""
}

// A Codex credential that rejects the stream at bootstrap fails over to the next
// one. The failed attempt's row has no id, since its buffered response.created was
// never delivered; the retry's row has the id the client received.
func TestCodexBootstrapFailoverRowsUseDeliveredIDs(t *testing.T) {
	proxy, _ := newLedgerTestServer(t, true, true)
	body := fmt.Sprintf(`{"model":%q,"stream":true,"input":"hi"}`, ledgerTestCodexModel)
	req, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/responses", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Usage-Tag", ledgerTestTag)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(payload), "resp_discarded") || !strings.Contains(string(payload), "resp_e2e") {
		t.Fatalf("client response %d: %s", resp.StatusCode, payload)
	}

	page := waitForLedgerRows(t, proxy, 2)
	if len(page.Requests) != 2 {
		t.Fatalf("ledger rows = %d, want 2: %+v", len(page.Requests), page.Requests)
	}
	// Each attempt's row is appended when that attempt ends, so commit order may
	// differ from attempt order.
	failed, delivered := page.Requests[0], page.Requests[1]
	if delivered.Failed {
		failed, delivered = delivered, failed
	}
	if !failed.Failed || failed.ResponseID != nil {
		t.Fatalf("failed attempt row: failed=%t response_id=%v", failed.Failed, failed.ResponseID)
	}
	if delivered.Failed || delivered.ResponseID == nil || *delivered.ResponseID != "resp_e2e" {
		t.Fatalf("delivered attempt row: failed=%t response_id=%v", delivered.Failed, delivered.ResponseID)
	}
	// Each attempt's row carries only that attempt's usage.
	if tokens := delivered.Tokens; tokens.InputUncached != 4 || tokens.Output != 2 || tokens.CacheRead != 0 {
		t.Fatalf("delivered attempt tokens = %+v, want 4 input and 2 output", tokens)
	}
	if tokens := failed.Tokens; tokens.InputUncached != 0 || tokens.Output != 0 {
		t.Fatalf("failed attempt tokens = %+v, want none", tokens)
	}
}

// A client that disconnects mid-stream leaves an aborted attempt: its row keeps the
// id the client received and reports the attempt as failed.
func TestClientDisconnectRecordsAbortedAttempt(t *testing.T) {
	proxy, _ := newLedgerTestServer(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hold-open"}]}`, ledgerTestClaudeModel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Usage-Tag", ledgerTestTag)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	received := make([]byte, 0, 512)
	buf := make([]byte, 512)
	for !strings.Contains(string(received), "msg_e2e_hold") {
		n, errRead := resp.Body.Read(buf)
		received = append(received, buf[:n]...)
		if errRead != nil {
			t.Fatalf("stream ended before message_start: %v %s", errRead, received)
		}
	}
	cancel()
	_ = resp.Body.Close()

	page := waitForLedgerRows(t, proxy, 1)
	if len(page.Requests) != 1 {
		t.Fatalf("ledger rows = %d, want 1", len(page.Requests))
	}
	row := page.Requests[0]
	if !row.Failed || row.ResponseID == nil || *row.ResponseID != "msg_e2e_hold" {
		t.Fatalf("row failed=%t response_id=%v, want an aborted row with msg_e2e_hold", row.Failed, row.ResponseID)
	}
}
