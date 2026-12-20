package api

import (
	"sync"

	"go-clouddrive/internal/shared/proto"
)

// Hub fans out space change events to connected WebSocket clients.
type Hub struct {
	mu   sync.Mutex
	subs map[int64]map[chan proto.Event]struct{}

	OnChange func() // called after every change to a space, if set
}

func NewHub() *Hub { return &Hub{subs: map[int64]map[chan proto.Event]struct{}{}} }

func (h *Hub) Subscribe(spaceIDs []int64, ch chan proto.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range spaceIDs {
		if h.subs[id] == nil {
			h.subs[id] = map[chan proto.Event]struct{}{}
		}
		h.subs[id][ch] = struct{}{}
	}
}

func (h *Hub) Unsubscribe(ch chan proto.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, set := range h.subs {
		delete(set, ch)
		if len(set) == 0 {
			delete(h.subs, id)
		}
	}
}

// Notify tells subscribers of a space that it advanced to seq. Slow clients
// that have an event pending already will catch up with the next fetch, so
// events are dropped rather than blocking.
func (h *Hub) Notify(spaceID, seq int64) {
	if h.OnChange != nil {
		h.OnChange()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[spaceID] {
		select {
		case ch <- proto.Event{Type: "changed", SpaceID: spaceID, Seq: seq}:
		default:
		}
	}
}

// userTopic is the subscription for events about a user rather than a space;
// negative so it never equals a space id.
func userTopic(userID int64) int64 { return -userID }

// NotifyUser tells a user's clients that the list of their spaces changed.
func (h *Hub) NotifyUser(userID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[userTopic(userID)] {
		select {
		case ch <- proto.Event{Type: "spaces"}:
		default:
		}
	}
}

// Limiter caps concurrent transfers per user.
type Limiter struct {
	mu   sync.Mutex
	max  int
	sems map[int64]chan struct{}
}

func NewLimiter(max int) *Limiter { return &Limiter{max: max, sems: map[int64]chan struct{}{}} }

// TryAcquire takes a transfer slot for userID. It returns a release func, or
// nil if all slots are busy.
func (l *Limiter) TryAcquire(userID int64) func() {
	l.mu.Lock()
	sem, ok := l.sems[userID]
	if !ok {
		sem = make(chan struct{}, l.max)
		l.sems[userID] = sem
	}
	l.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }
	default:
		return nil
	}
}
