package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	"github.com/google/uuid"
)

var (
	ErrNoSession     = errors.New("no agent session")
	ErrSessionClosed = errors.New("agent session closed")
	ErrUnsupported   = errors.New("agent does not support command completion")
)

const defaultCompletionTimeoutMs = 2000

func requestTimeoutMs(ctx context.Context) int32 {
	if deadline, ok := ctx.Deadline(); ok {
		ms := time.Until(deadline).Milliseconds()
		if ms <= 0 {
			return 1
		}
		if ms > 30000 {
			return 30000
		}
		return int32(ms)
	}
	return defaultCompletionTimeoutMs
}

// Sends one command completion query on this session and waits for its correlated response
func (s *Session) requestCommandCompletion(ctx context.Context, command string, cursor *int32) (*agentv1.CommandCompletionResponse, error) {
	respCh := make(chan *agentv1.CommandCompletionResponse, 1)
	requestID := uuid.New().String()

	s.mu.Lock()
	if s.isClosed {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: server %s", ErrSessionClosed, s.ServerID)
	}
	if !s.commandCompletion {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: server %s", ErrUnsupported, s.ServerID)
	}
	s.pending[requestID] = respCh
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.pending, requestID)
		s.mu.Unlock()
	}()

	err := s.send(ctx, &agentv1.PanelMessage{Payload: &agentv1.PanelMessage_CommandCompletionRequest{
		CommandCompletionRequest: &agentv1.CommandCompletionRequest{
			RequestId: requestID,
			Command:   command,
			Cursor:    cursor,
			TimeoutMs: requestTimeoutMs(ctx),
		},
	}})
	if err != nil {
		return nil, err
	}

	select {
	case resp := <-respCh:
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closed:
		return nil, fmt.Errorf("%w: server %s", ErrSessionClosed, s.ServerID)
	}
}

// Delivers a completion response only to a request registered on this session
func (s *Session) resolveCommandCompletion(resp *agentv1.CommandCompletionResponse) {
	if resp == nil || resp.GetRequestId() == "" {
		return
	}
	s.mu.Lock()
	ch := s.pending[resp.GetRequestId()]
	if ch != nil {
		delete(s.pending, resp.GetRequestId())
	}
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- resp:
		default:
		}
	}
}
