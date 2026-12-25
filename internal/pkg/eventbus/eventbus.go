package eventbus

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

type EventType string

const (
	EventLibraryChanged     EventType = "LibraryChanged"
	EventUserDataChanged    EventType = "UserDataChanged"
	EventPlaybackStart      EventType = "PlaybackStart"
	EventPlaybackProgress   EventType = "PlaybackProgress"
	EventPlaybackStop       EventType = "PlaybackStop"
	EventSessionUpdated     EventType = "SessionUpdated"
	EventTaskProgress       EventType = "TaskProgress"
	EventActivityLogCreated EventType = "ActivityLogCreated"

	defaultMaxConcurrentHandlers = 256
	defaultHandlerTimeout        = 30 * time.Second
)

type Event struct {
	Type    EventType
	Payload any
}

type Handler func(ctx context.Context, e Event)

type Bus struct {
	mu       sync.RWMutex
	handlers map[EventType][]Handler
	sem      chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	closed   bool
	wg       sync.WaitGroup
}

func New() *Bus {
	ctx, cancel := context.WithCancel(context.Background())
	return &Bus{
		handlers: make(map[EventType][]Handler),
		sem:      make(chan struct{}, defaultMaxConcurrentHandlers),
		ctx:      ctx,
		cancel:   cancel,
	}
}

func (b *Bus) Subscribe(eventType EventType, h Handler) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handlers == nil {
		b.handlers = make(map[EventType][]Handler)
	}
	b.handlers[eventType] = append(b.handlers[eventType], h)
}

func (b *Bus) Publish(_ context.Context, e Event) {
	if b == nil {
		return
	}
	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return
	}
	hs := b.handlers[e.Type]
	if len(hs) == 0 {
		b.mu.RUnlock()
		return
	}
	parentCtx := b.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	for _, h := range hs {
		fn := h
		select {
		case b.sem <- struct{}{}:
			b.wg.Add(1)
			go func() {
				defer b.wg.Done()
				defer func() {
					if r := recover(); r != nil {
						slog.Error("eventbus handler panicked", "event", e.Type, "panic", r)
					}
					<-b.sem
				}()
				hCtx, cancel := context.WithTimeout(parentCtx, defaultHandlerTimeout)
				defer cancel()
				fn(hCtx, e)
			}()
		default:
			slog.Warn("eventbus concurrency limit reached, dropping event", "event", e.Type)
		}
	}
	b.mu.RUnlock()
}

// Close stops dispatching new events, cancels in-flight handler contexts, and waits
// until all active handlers exit or ctx expires.
func (b *Bus) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	b.closed = true
	cancel := b.cancel
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ctx == nil {
		b.wg.Wait()
		return nil
	}
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
