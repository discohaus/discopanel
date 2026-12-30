package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
)

func TestHubCapabilitiesFromRuntimeAndJVMHello(t *testing.T) {
	hub := NewHub(nil, nil, nil, nil)

	// Older runtime without capabilities
	sessOld := hub.Attach("srv-old", "", &agentv1.Hello{
		ServerId: "srv-old",
		Source:   agentv1.HelloSource_HELLO_SOURCE_RUNTIME,
	}, nil)
	defer hub.Detach("srv-old", sessOld)

	if !errors.Is(hub.CheckCommandCompletion("srv-old"), ErrUnsupported) {
		t.Fatal("expected older runtime without capabilities to report unsupported")
	}
	_, err := hub.RequestCommandCompletion(context.Background(), "srv-old", "help", nil)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for older runtime, got %v", err)
	}

	// JVM Hello later advertises capability on the same session
	hub.HandleMessage(context.Background(), "srv-old", sessOld, &agentv1.AgentMessage{
		Payload: &agentv1.AgentMessage_Hello{
			Hello: &agentv1.Hello{
				ServerId:     "srv-old",
				Source:       agentv1.HelloSource_HELLO_SOURCE_JVM,
				Capabilities: &agentv1.AgentCapabilities{CommandCompletion: true},
			},
		},
	})
	if hub.CheckCommandCompletion("srv-old") != nil {
		t.Fatal("expected JVM hello capabilities to enable command completion")
	}
	sessOld.applyCapabilities(&agentv1.AgentCapabilities{})
	if !errors.Is(hub.CheckCommandCompletion("srv-old"), ErrUnsupported) {
		t.Fatal("explicit capability withdrawal ignored")
	}
}

func TestHubSessionReconnectRejectsStaleRequestsAndResponses(t *testing.T) {
	hub := NewHub(nil, nil, nil, nil)

	caps := &agentv1.AgentCapabilities{CommandCompletion: true}
	sess1 := hub.Attach("srv-1", "", &agentv1.Hello{
		ServerId:     "srv-1",
		Source:       agentv1.HelloSource_HELLO_SOURCE_RUNTIME,
		Capabilities: caps,
	}, nil)

	errCh := make(chan error, 1)
	go func() {
		_, err := hub.RequestCommandCompletion(context.Background(), "srv-1", "give ", nil)
		errCh <- err
	}()

	// Wait for the request to be dispatched to sess1
	var reqID string
	select {
	case msg := <-sess1.Outbound():
		req := msg.GetCommandCompletionRequest()
		if req == nil || req.GetRequestId() == "" {
			t.Fatalf("expected CommandCompletionRequest, got %+v", msg)
		}
		if req.GetTimeoutMs() <= 0 {
			t.Fatalf("expected positive timeout_ms, got %d", req.GetTimeoutMs())
		}
		reqID = req.GetRequestId()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for outbound request on sess1")
	}

	// Reconnect replaces sess1 with sess2
	sess2 := hub.Attach("srv-1", "", &agentv1.Hello{
		ServerId:     "srv-1",
		Source:       agentv1.HelloSource_HELLO_SOURCE_RUNTIME,
		Capabilities: caps,
	}, nil)
	defer hub.Detach("srv-1", sess2)

	// In-flight request on sess1 must fail with ErrSessionClosed
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("expected ErrSessionClosed on reconnect, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stale request to abort on reconnect")
	}

	// Late response arriving on old sess1 must be ignored and not leak to sess2
	hub.HandleMessage(context.Background(), "srv-1", sess1, &agentv1.AgentMessage{
		Payload: &agentv1.AgentMessage_CommandCompletionResponse{
			CommandCompletionResponse: &agentv1.CommandCompletionResponse{
				RequestId: reqID,
				Ready:     true,
			},
		},
	})

	// New request on sess2 works cleanly
	respCh := make(chan *agentv1.CommandCompletionResponse, 1)
	go func() {
		resp, err := hub.RequestCommandCompletion(context.Background(), "srv-1", "gamemode ", nil)
		if err != nil {
			t.Errorf("sess2 request failed: %v", err)
			return
		}
		respCh <- resp
	}()

	select {
	case msg := <-sess2.Outbound():
		id := msg.GetCommandCompletionRequest().GetRequestId()
		hub.HandleMessage(context.Background(), "srv-1", sess2, &agentv1.AgentMessage{
			Payload: &agentv1.AgentMessage_CommandCompletionResponse{
				CommandCompletionResponse: &agentv1.CommandCompletionResponse{
					RequestId: id,
					Ready:     true,
					Tokens:    []*agentv1.CommandToken{{Text: "creative"}},
				},
			},
		})
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for outbound request on sess2")
	}

	select {
	case resp := <-respCh:
		if len(resp.GetTokens()) != 1 || resp.GetTokens()[0].GetText() != "creative" {
			t.Fatalf("unexpected sess2 response: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sess2 response")
	}
}
