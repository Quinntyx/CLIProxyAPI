package executor

import "context"

// WebsocketInput is a frame from the single downstream reader. Err terminates
// the connection; Payload is owned by the receiver and must not be replayed.
type WebsocketInput struct {
	Payload []byte
	Err     error
}

// WebsocketTurn is how the gateway reads one follow-up frame on an open
// upstream connection.
type WebsocketTurn struct {
	// Model is the base model the turn runs on.
	Model string
	// DispatchModel is the model id the turn dispatches to: its tier's own
	// "<base>:<tier>" route when it has one, otherwise Model. A connection can
	// serve a turn only when both resolve to the same DispatchModel.
	DispatchModel string
	// SpeedTier is the canonical tier owed upstream, or "".
	SpeedTier string
	// ServiceTier is the service tier recorded for usage.
	ServiceTier string
}

// WebsocketTurnResolver reads a frame given the model it runs on: the frame's
// own model, or the model it inherits from the connection's first request.
type WebsocketTurnResolver func(model string, payload []byte) *WebsocketTurn

type websocketTurnResolverKey struct{}

// WithWebsocketTurnResolver lets executors read follow-up frames the way the
// gateway reads requests. Without one (Home mode), frames go out as sent.
func WithWebsocketTurnResolver(ctx context.Context, resolve WebsocketTurnResolver) context.Context {
	return context.WithValue(ctx, websocketTurnResolverKey{}, resolve)
}

// WebsocketTurnResolverFromContext returns the gateway's frame resolver, or nil.
func WebsocketTurnResolverFromContext(ctx context.Context) WebsocketTurnResolver {
	if ctx == nil {
		return nil
	}
	resolve, _ := ctx.Value(websocketTurnResolverKey{}).(WebsocketTurnResolver)
	return resolve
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
