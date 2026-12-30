package command

import (
	"context"
	"errors"
	"time"

	"github.com/discohaus/discopanel/internal/agent"
	"github.com/discohaus/discopanel/pkg/logger"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

type AgentCompletionProvider interface {
	CheckCommandCompletion(serverID string) error
	RequestCommandCompletion(ctx context.Context, serverID, command string, cursor *int32) (*agentv1.CommandCompletionResponse, error)
}

// Result of one native in-JVM command completion query
type CompletionResult struct {
	Tokens       []*v1.CommandToken
	ReplaceStart int32
	ReplaceEnd   int32
	UsageHints   []string
	Status       v1.CommandCompletionStatus
}

// Serves live command completions directly from each server's in-JVM agent
type Completion struct {
	logger *logger.Logger
	agent  AgentCompletionProvider
}

func NewCompletion(log *logger.Logger, provider AgentCompletionProvider) *Completion {
	return &Completion{logger: log, agent: provider}
}

func (c *Completion) Availability(serverID string) (available, unsupported bool) {
	if c.agent == nil || serverID == "" {
		return false, false
	}
	err := c.agent.CheckCommandCompletion(serverID)
	return err == nil, errors.Is(err, agent.ErrUnsupported)
}

// Counts UTF-16 code units to match JavaScript and Java cursor indices
func utf16Len(s string) int32 {
	var n int32
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func clampCursorUTF16(cmd string, cursor *int32) int32 {
	maxPos := utf16Len(cmd)
	if cursor != nil && *cursor >= 0 && *cursor <= maxPos {
		return *cursor
	}
	return maxPos
}

func (c *Completion) GetCompletion(ctx context.Context, serverID, cmd string, cursor *int32) (*CompletionResult, error) {
	if err := validateCommand(cmd); err != nil {
		return nil, err
	}

	defaultPos := clampCursorUTF16(cmd, cursor)
	unavailable := &CompletionResult{
		ReplaceStart: defaultPos,
		ReplaceEnd:   defaultPos,
		Status:       v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNAVAILABLE,
	}
	notReady := &CompletionResult{
		ReplaceStart: defaultPos,
		ReplaceEnd:   defaultPos,
		Status:       v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_NOT_READY,
	}

	if available, unsupported := c.Availability(serverID); !available {
		if unsupported {
			unavailable.Status = v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNSUPPORTED
		}
		return unavailable, nil
	}

	agentCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	response, err := c.agent.RequestCommandCompletion(agentCtx, serverID, cmd, cursor)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if c.logger != nil {
			c.logger.Debug("Agent command completion failed: serverId=%s, err=%v", serverID, err)
		}
		if errors.Is(err, agent.ErrUnsupported) {
			unavailable.Status = v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_UNSUPPORTED
			return unavailable, nil
		}
		if errors.Is(err, agent.ErrNoSession) || errors.Is(err, agent.ErrSessionClosed) {
			return unavailable, nil
		}
		return notReady, nil
	}
	if response == nil || !response.GetReady() {
		return notReady, nil
	}

	return &CompletionResult{
		Tokens:       toV1CommandTokens(response.GetTokens()),
		ReplaceStart: response.GetReplaceStart(),
		ReplaceEnd:   response.GetReplaceEnd(),
		UsageHints:   response.GetUsageHints(),
		Status:       v1.CommandCompletionStatus_COMMAND_COMPLETION_STATUS_READY,
	}, nil
}

// Converts agent completion tokens to the panel API shape
func toV1CommandTokens(in []*agentv1.CommandToken) []*v1.CommandToken {
	out := make([]*v1.CommandToken, 0, len(in))
	for _, t := range in {
		if t == nil {
			continue
		}
		out = append(out, &v1.CommandToken{
			Text:       t.GetText(),
			IsOptional: t.GetIsOptional(),
			IsArgument: t.GetIsArgument(),
			IsStatic:   t.GetIsStatic(),
			IsPlayer:   t.GetIsPlayer(),
			Tooltip:    t.GetTooltip(),
		})
	}
	return out
}
