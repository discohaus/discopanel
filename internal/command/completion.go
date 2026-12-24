package command

import (
	"context"
	"time"

	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/pkg/logger"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

type AgentCompletionProvider interface {
	Connected(serverID string) bool
	RequestCommandCompletion(ctx context.Context, serverID, command string, cursor *int32) (*agentv1.CommandCompletionResponse, error)
}

// Result of one native in-JVM command completion query
type CompletionResult struct {
	Tokens       []*v1.CommandToken
	ReplaceStart int32
	ReplaceEnd   int32
	UsageHints   []string
}

// Serves live command completions directly from each server's in-JVM agent
type Completion struct {
	logger *logger.Logger
	agent  AgentCompletionProvider
}

func NewCompletion(log *logger.Logger) *Completion {
	return &Completion{
		logger: log,
	}
}

func (c *Completion) SetAgent(agent AgentCompletionProvider) {
	c.agent = agent
}

// Every server running under discoruntime attaches the native JVM completion agent
func (c *Completion) IsAvailable(_ context.Context, _ string) (bool, error) {
	return c.agent != nil, nil
}

func (c *Completion) GetCompletion(ctx context.Context, serverID, cmd string, cursor *int32) (*CompletionResult, error) {
	if err := validateCommand(cmd); err != nil {
		return nil, err
	}

	defaultPos := int32(len(cmd))
	if cursor != nil && *cursor >= 0 && int(*cursor) <= len(cmd) {
		defaultPos = *cursor
	}
	empty := &CompletionResult{
		ReplaceStart: defaultPos,
		ReplaceEnd:   defaultPos,
	}

	if c.agent == nil || !c.agent.Connected(serverID) {
		return empty, nil
	}

	agentCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	response, err := c.agent.RequestCommandCompletion(agentCtx, serverID, cmd, cursor)
	cancel()
	if err != nil {
		c.logger.Debug("Agent command completion failed: serverId=%s, err=%v", serverID, err)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return empty, nil
	}
	if response == nil || !response.GetReady() {
		return empty, nil
	}

	return &CompletionResult{
		Tokens:       metrics.ToV1CommandTokens(response.GetTokens()),
		ReplaceStart: response.GetReplaceStart(),
		ReplaceEnd:   response.GetReplaceEnd(),
		UsageHints:   response.GetUsageHints(),
	}, nil
}
