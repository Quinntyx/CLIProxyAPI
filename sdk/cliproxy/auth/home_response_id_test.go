package auth

import (
	"context"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/responseid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type homeClaudeExecutor struct {
	homeExecutionExecutor
}

func (e *homeClaudeExecutor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.ctx = ctx
	return cliproxyexecutor.Response{Payload: []byte(`{"id":"msg_home","type":"message","role":"assistant","content":[]}`)}, nil
}

// Releasing a Home attempt cancels its context; the body must be delivered first,
// or the capture ends without the id the client receives.
func TestHomeExecuteRecordsDeliveredResponseID(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(homeExecutionDispatcher{}, executionregistry.New(), 1)
	executor := &homeClaudeExecutor{}
	manager.RegisterExecutor(executor)

	ctx := coreusage.WithAttribution(context.Background(), coreusage.Attribution{Tag: "t3:home"})
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	if _, errExecute := manager.Execute(ctx, []string{"home-execution"}, cliproxyexecutor.Request{Model: "test"}, opts); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if executor.ctx == nil {
		t.Fatal("executor did not receive an attempt context")
	}
	got := make(chan responseid.Final, 1)
	responseid.AfterFinal(executor.ctx, func(f responseid.Final) { got <- f })
	if final := <-got; final.ID != "msg_home" || final.Aborted {
		t.Fatalf("final = %+v, want msg_home, not aborted", final)
	}
}
