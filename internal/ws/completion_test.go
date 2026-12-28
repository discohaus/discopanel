package ws

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/discohaus/discopanel/internal/agent"
	"github.com/discohaus/discopanel/internal/command"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/rbac"
	"github.com/discohaus/discopanel/pkg/config"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"google.golang.org/protobuf/proto"
)

func TestCompletionIsolationAndDisconnect(t *testing.T) {
	c := &Client{done: make(chan struct{})}
	first, _ := c.beginCompletion(1)
	other, _ := c.beginCompletion(2)
	latest, _ := c.beginCompletion(1)
	if first.Err() == nil || other.Err() != nil || latest.Err() != nil {
		t.Fatal("cancellation escaped its console")
	}
	c.cleanup()
	if other.Err() == nil || latest.Err() == nil {
		t.Fatal("pending requests survived disconnect")
	}
}

func TestCompletionResponseCorrelation(t *testing.T) {
	c := &Client{send: make(chan []byte, 1)}
	req := &v1.CommandCompletionsMessage{ServerId: "one", Command: "help", Cursor: proto.Int32(0), RequestId: 42}
	result := &command.CompletionResult{Status: v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_NOT_READY}
	c.sendCommandCompletionsResult(req, result)
	var msg v1.WebSocketServerMessage
	if err := proto.Unmarshal(<-c.send, &msg); err != nil {
		t.Fatal(err)
	}
	res := msg.GetCommandCompletionsResult()
	if res.GetRequestId() != 42 || res.Status != result.Status || res.Cursor == nil || *res.Cursor != 0 || res.Command != req.Command || res.ServerId != req.ServerId {
		t.Fatal(res)
	}
}

func TestCompletionMessageThroughAgentSession(t *testing.T) {
	cfg := &config.Config{}
	cfg.Database.Path = filepath.Join(t.TempDir(), "permissions.db")
	cfg.Database.AutoMigrate = true
	store, err := storage.NewSQLiteStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	agents := agent.NewHub(nil, nil, nil, nil)
	session := agents.Attach("one", "", &agentv1.Hello{Capabilities: &agentv1.AgentCapabilities{CommandCompletion: true}}, nil)
	defer agents.Detach("one", session)
	c := &Client{hub: &Hub{enforcer: enforcer, completion: command.NewCompletion(nil, agents)}, send: make(chan []byte, 2), done: make(chan struct{})}
	defer c.cleanup()
	req := &v1.CommandCompletionsMessage{ServerId: "one", Command: "ga", Cursor: proto.Int32(2), RequestId: 77, ConsoleId: 3}
	wire, err := proto.Marshal(&v1.WebSocketClientMessage{Type: v1.WSMessageType_WS_MESSAGE_TYPE_COMMAND_COMPLETIONS, Payload: &v1.WebSocketClientMessage_CommandCompletions{CommandCompletions: req}})
	if err != nil {
		t.Fatal(err)
	}
	receive := func() *v1.CommandCompletionsResultMessage {
		t.Helper()
		select {
		case data := <-c.send:
			var msg v1.WebSocketServerMessage
			if err := proto.Unmarshal(data, &msg); err != nil {
				t.Fatal(err)
			}
			res := msg.GetCommandCompletionsResult()
			if res.GetRequestId() != req.RequestId {
				t.Fatalf("missing response ID: %v", res)
			}
			return res
		case <-time.After(time.Second):
			t.Fatal("missing websocket reply")
			return nil
		}
	}
	c.setIdentity(&v1.User{Id: "viewer"}, authModeToken, "")
	c.handleMessage(wire)
	if res := receive(); len(res.Tokens) != 0 || res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNAVAILABLE {
		t.Fatal(res)
	}
	c.setIdentity(&v1.User{Id: "operator", Roles: []string{"admin"}}, authModeToken, "")
	c.handleMessage(wire)
	select {
	case msg := <-session.Outbound():
		q := msg.GetCommandCompletionRequest()
		if q.GetCommand() != "ga" || q.GetCursor() != 2 || q.GetRequestId() == "" {
			t.Fatal(q)
		}
		agents.HandleMessage(context.Background(), "one", session, &agentv1.AgentMessage{Payload: &agentv1.AgentMessage_CommandCompletionResponse{
			CommandCompletionResponse: &agentv1.CommandCompletionResponse{RequestId: q.RequestId, Ready: true, ReplaceEnd: 2, Tokens: []*agentv1.CommandToken{{Text: "gamemode"}}},
		}})
	case <-time.After(time.Second):
		t.Fatal("missing agent request")
	}
	if res := receive(); res.Status != v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_READY || res.ReplaceEnd != 2 || len(res.Tokens) != 1 || res.Tokens[0].Text != "gamemode" {
		t.Fatal(res)
	}
}
