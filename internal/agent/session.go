package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
)

// Represents one connected agent bidirectional stream and owns its session-scoped state
type Session struct {
	ServerID string
	DataPath string
	sendCh   chan *agentv1.PanelMessage
	closed   chan struct{}
	cancel   context.CancelFunc
	once     sync.Once

	mu                sync.Mutex
	isClosed          bool
	commandCompletion bool
	pending           map[string]chan *agentv1.CommandCompletionResponse
}

func newSession(serverID, dataPath string, caps *agentv1.AgentCapabilities, cancel context.CancelFunc) *Session {
	s := &Session{
		ServerID: serverID,
		DataPath: dataPath,
		sendCh:   make(chan *agentv1.PanelMessage, 64),
		closed:   make(chan struct{}),
		cancel:   cancel,
		pending:  make(map[string]chan *agentv1.CommandCompletionResponse),
	}
	s.applyCapabilities(caps)
	return s
}

// Returns outbound message channel for the stream handler
func (s *Session) Outbound() <-chan *agentv1.PanelMessage {
	return s.sendCh
}

// Returns channel closed when the session ends
func (s *Session) Closed() <-chan struct{} {
	return s.closed
}

// Reports whether this agent session advertised command completion support
func (s *Session) checkCommandCompletion() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed {
		return ErrSessionClosed
	}
	if !s.commandCompletion {
		return ErrUnsupported
	}
	return nil
}

func (s *Session) applyCapabilities(caps *agentv1.AgentCapabilities) {
	if caps == nil {
		return
	}
	s.mu.Lock()
	s.commandCompletion = caps.GetCommandCompletion()
	s.mu.Unlock()
}

func (s *Session) send(ctx context.Context, msg *agentv1.PanelMessage) error {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case s.sendCh <- msg:
		return nil
	case <-s.closed:
		return fmt.Errorf("%w: server %s", ErrSessionClosed, s.ServerID)
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("agent session for server %s is not draining", s.ServerID)
	}
}

// Closes session, cancels its stream context, and clears pending session requests
func (s *Session) close() {
	s.once.Do(func() {
		s.mu.Lock()
		s.isClosed = true
		clear(s.pending)
		s.mu.Unlock()
		if s.cancel != nil {
			s.cancel()
		}
		close(s.closed)
	})
}
