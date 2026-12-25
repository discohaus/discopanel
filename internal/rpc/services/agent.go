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
	store.OnAgentTokenChange(hub.Disconnect)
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

	var sess *metrics.Session
	err = s.store.WithAgentToken(sessCtx, server.AgentTokenHash, func(current *v1.Server) {
		if current.Id == server.Id {
			sess = s.hub.Attach(current.Id, current.DataPath, hello, cancel)
		}
	})
	if err != nil {
		return s.tokenError(err)
	}
	if sess == nil {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("invalid agent token"))
	}
	defer s.hub.Detach(server.Id, sess)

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
		case msg := <-sess.Outbound():
			// Keep Send on the handler goroutine so it cannot race stream teardown.
			if sessCtx.Err() != nil {
				return nil
			}
			if err := stream.Send(msg); err != nil {
				return err
			}
		case <-sessCtx.Done():
			return nil
		case err := <-recvErr:
			if errors.Is(err, io.EOF) || connect.CodeOf(err) == connect.CodeCanceled {
				return nil
			}
			return err
		case msg := <-recvMsg:
			s.hub.HandleMessage(sessCtx, sess, msg)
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
		return nil, s.tokenError(err)
	}
	return server, nil
}

func (s *AgentService) tokenError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("invalid agent token"))
	}
	s.log.Error("agent: token lookup failed: %v", err)
	return connect.NewError(connect.CodeUnavailable, errors.New("token lookup failed, retry"))
}
