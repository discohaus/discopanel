package events

import (
	"context"
	"sync"

	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

// Server lifecycle event payload
type Event struct {
	Type     v1.TriggeredEventType
	ServerId string
	Data     map[string]string
}

// Event data indicating a stop was triggered by restart
const (
	StopReasonKey     = "reason"
	StopReasonRestart = "restart"
)

// Event callback invoked serially on its own queue
type Handler func(ctx context.Context, event Event)

// Per-subscriber queue buffer size before Emit blocks
const handlerQueueSize = 256

type delivery struct {
	ctx   context.Context
	event Event
}

type subscriber struct {
	queue chan delivery
}

// Fan-out event dispatcher for server lifecycle events
type Bus struct {
	log  *logger.Logger
	mu   sync.RWMutex
	subs []*subscriber
}

func NewBus(log *logger.Logger) *Bus {
	return &Bus{log: log}
}

// Registers a handler to receive emitted events in order
func (b *Bus) Subscribe(h Handler) {
	if h == nil {
		return
	}
	sub := &subscriber{queue: make(chan delivery, handlerQueueSize)}
	go sub.run(h, b.log)
	b.mu.Lock()
	b.subs = append(b.subs, sub)
	b.mu.Unlock()
}

// Drains queued events and isolates handler panics
func (s *subscriber) run(h Handler, log *logger.Logger) {
	for d := range s.queue {
		deliver(h, d, log)
	}
}

// Invokes a handler and recovers from panics
func deliver(h Handler, d delivery, log *logger.Logger) {
	defer func() {
		if r := recover(); r != nil && log != nil {
			log.Error("event bus: handler panic on %s: %v", d.event.Type, r)
		}
	}()
	h(d.ctx, d.event)
}

// Dispatches an event to all registered handlers
func (b *Bus) Emit(ctx context.Context, event Event) {
	b.mu.RLock()
	subs := make([]*subscriber, len(b.subs))
	copy(subs, b.subs)
	b.mu.RUnlock()

	if b.log != nil {
		b.log.Debug("event bus: %s for server %s (%d handlers)", event.Type, event.ServerId, len(subs))
	}

	// Detach request cancellation while preserving context values
	d := delivery{ctx: context.WithoutCancel(ctx), event: event}
	for _, s := range subs {
		select {
		case s.queue <- d:
		default:
			if b.log != nil {
				b.log.Warn("event bus: slow subscriber, waiting to deliver %s", event.Type)
			}
			s.queue <- d
		}
	}
}
