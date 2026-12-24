package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/pkg/logger"
	agentv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/agent/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"gorm.io/gorm"
)

// Handles bidirectional telemetry streams from server agents
type AgentService struct {
	store *storage.Store
	hub   *metrics.Hub
	log   *logger.Logger
}

func NewAgentService(store *storage.Store, hub *metrics.Hub, log *logger.Logger) *AgentService {
	return &AgentService{store: store, hub: hub, log: log}
}

// Runs the bidirectional session stream for one agent
func (s *AgentService) Session(ctx context.Context, stream *connect.BidiStream[agentv1.AgentMessage, agentv1.PanelMessage]) error {
	server, err := s.authenticate(ctx, stream.RequestHeader().Get("Authorization"))
	if err != nil {
		return err
	}

	first, err := stream.Receive()
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("expected hello: %w", err))
	}
	hello := first.GetHello()
	if hello == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("first message must be a hello"))
	}
	if hello.GetServerId() != server.Id {
		return connect.NewError(connect.CodePermissionDenied, errors.New("hello server id does not match token"))
	}

	// Cancel stream goroutines if a newer agent session connects
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sess := s.hub.Attach(server.Id, server.DataPath, hello, cancel)
	defer s.hub.Detach(server.Id, sess)

	// Forward outbound panel commands concurrently with incoming telemetry
	sendErr := make(chan error, 1)
	go func() {
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-sess.Closed():
				sendErr <- nil
				return
			case msg := <-sess.Outbound():
				if err := stream.Send(msg); err != nil {
					sendErr <- err
					return
				}
			}
		}
	}()

	// Read in a goroutine so context cancellation unblocks
	recvMsg := make(chan *agentv1.AgentMessage)
	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Receive()
			if err != nil {
				recvErr <- err
				return
			}
			select {
			case recvMsg <- msg:
			case <-sessCtx.Done():
				return
			}
		}
	}()

	for {
		select {
		case err := <-sendErr:
			return err
		case <-sessCtx.Done():
			return nil
		case err := <-recvErr:
			if errors.Is(err, io.EOF) || connect.CodeOf(err) == connect.CodeCanceled {
				return nil
			}
			return err
		case msg := <-recvMsg:
			s.hub.HandleMessage(sessCtx, server.Id, msg)
		}
	}
}

func (s *AgentService) authenticate(ctx context.Context, authHeader string) (*v1.Server, error) {
	token := strings.TrimPrefix(strings.TrimPrefix(authHeader, "Bearer "), "bearer ")
	if token == "" || !strings.HasPrefix(token, "dpa_") {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing agent token"))
	}
	sum := sha256.Sum256([]byte(token))
	server, err := s.store.GetServerByAgentTokenHash(ctx, hex.EncodeToString(sum[:]))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid agent token"))
		}
		// Return unavailable on database errors instead of invalid token
		s.log.Error("agent: token lookup failed: %v", err)
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("token lookup failed, retry"))
	}
	return server, nil
}
