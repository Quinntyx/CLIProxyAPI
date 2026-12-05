package executor

import "context"

// WebsocketInput is a frame from the single downstream reader. Err terminates
// the connection; Payload is owned by the receiver and must not be replayed.
type WebsocketInput struct {
	Payload []byte
	Err     error
	// Turn is the gateway's reading of this frame's model and speed tier, or
	// nil when the gateway leaves frames as sent (Home mode).
	Turn *WebsocketTurn
}

// WebsocketTurn is how the gateway resolved one downstream frame.
type WebsocketTurn struct {
	// Model is the base model the frame runs on, or "" when it names none.
	Model string
	// SpeedTier is the canonical tier owed upstream, or "".
	SpeedTier string
	// ServiceTier is the service tier recorded for usage.
	ServiceTier string
	// Reroute reports that the frame dispatches to another model route target
	// (its tier's own route), which the open connection cannot serve.
	Reroute bool
}
type websocketInputKey struct{}

func WithWebsocketInput(ctx context.Context, input <-chan WebsocketInput) context.Context {
	return context.WithValue(ctx, websocketInputKey{}, input)
}
func WebsocketInputFromContext(ctx context.Context) <-chan WebsocketInput {
	if ctx == nil {
		return nil
	}
	input, _ := ctx.Value(websocketInputKey{}).(<-chan WebsocketInput)
	return input
}

// WithWebsocketAuthCheck supplies the live account-state check for a bound
// connection. It may reject further frames but never select another account.
type websocketAuthCheckKey struct{}

func WithWebsocketAuthCheck(ctx context.Context, check func(string) bool) context.Context {
	return context.WithValue(ctx, websocketAuthCheckKey{}, check)
}
func WebsocketAuthEnabled(ctx context.Context, authID string) bool {
	if ctx == nil {
		return true
	}
	check, _ := ctx.Value(websocketAuthCheckKey{}).(func(string) bool)
	return check == nil || check(authID)
}
