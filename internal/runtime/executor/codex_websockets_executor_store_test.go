package executor

import (
	"testing"

	"github.com/gorilla/websocket"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexWebsocketsExecutor_CloseAllReleasesSessions(t *testing.T) {
	sessionID := "test-session-store-survives-replace"

	globalCodexWebsocketSessionStore.mu.Lock()
	delete(globalCodexWebsocketSessionStore.sessions, sessionID)
	globalCodexWebsocketSessionStore.mu.Unlock()

	exec1 := NewCodexWebsocketsExecutor(nil)
	sess1 := exec1.getOrCreateSession(sessionID)
	if sess1 == nil {
		t.Fatalf("expected session to be created")
	}

	exec2 := NewCodexWebsocketsExecutor(nil)
	sess2 := exec2.getOrCreateSession(sessionID)
	if sess2 == nil {
		t.Fatalf("expected session to be available across executors")
	}
	if sess1 != sess2 {
		t.Fatalf("expected the same session instance across executors")
	}

	exec1.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID)

	globalCodexWebsocketSessionStore.mu.Lock()
	_, stillPresent := globalCodexWebsocketSessionStore.sessions[sessionID]
	globalCodexWebsocketSessionStore.mu.Unlock()
	if stillPresent {
		t.Fatalf("expected session to be removed after executor shutdown")
	}

	exec2.CloseExecutionSession(sessionID)
}

func TestCodexInterruptBoundToSocketAndResponse(t *testing.T) {
	conn := &websocket.Conn{}
	sess := &codexWebsocketSession{conn: conn, interruptConn: conn, interruptID: "r1"}
	for _, payload := range []string{
		`{"type":"response.create","response_id":"r1"}`,
		`{"type":"response.interrupt","response_id":"other"}`,
		`{"type":"response.interrupt","response_id":"r1","type":"response.create"}`,
		`{"type":"response.interrupt","response_id":"r1","response_id":"other"}`,
	} {
		if err := sess.interrupt([]byte(payload)); err == nil {
			t.Fatalf("unexpectedly forwarded %s", payload)
		}
	}
	sess.conn = &websocket.Conn{}
	if err := sess.interrupt([]byte(`{"type":"response.interrupt","response_id":"r1"}`)); err == nil {
		t.Fatal("interrupt followed a replacement connection")
	}
}
