package openai

import (
	"context"

	"github.com/gorilla/websocket"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// readResponsesWebsocketInput is the only downstream reader when enabled.
// In per-turn mode only interrupts can bypass the normal dispatch queue.
// The bounded queue backpressures clients instead of retaining unlimited input.
func readResponsesWebsocketInput(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, interrupt func([]byte) error) <-chan cliproxyexecutor.WebsocketInput {
	input := make(chan cliproxyexecutor.WebsocketInput, 16)
	go func() {
		defer close(input)
		for {
			kind, payload, err := conn.ReadMessage()
			if err != nil {
				cancel()
				return
			}
			if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
				continue
			}
			if interrupt != nil && gjson.GetBytes(payload, "type").String() == "response.interrupt" {
				if errInterrupt := interrupt(payload); errInterrupt != nil {
					cancel()
					return
				}
				continue
			}
			select {
			case input <- cliproxyexecutor.WebsocketInput{Payload: payload}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return input
}
