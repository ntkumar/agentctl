package monitor

import (
	"sync"
	"time"
)

// Event is one item in the activity feed.
type Event struct {
	Seq       uint64    `json:"seq"`
	Time      time.Time `json:"time"`
	AgentID   string    `json:"agent_id"`
	AgentName string    `json:"agent_name"`
	// Type: lifecycle | prompt | tool | message | error | net | control | report
	Type    string `json:"type"`
	Summary string `json:"summary"`
	Sub     bool   `json:"sub,omitempty"`
}

// Message is what subscribers receive: either a state snapshot or an event.
type Message struct {
	State *State
	Event *Event
}

// Hub keeps a bounded event history and fans out to subscribers. Slow
// subscribers lose messages instead of blocking the monitor.
type Hub struct {
	mu     sync.Mutex
	seq    uint64
	ring   []Event
	next   int
	full   bool
	subs   map[chan Message]struct{}
	latest *State
}

// NewHub keeps the last size events.
func NewHub(size int) *Hub {
	return &Hub{ring: make([]Event, size), subs: map[chan Message]struct{}{}}
}

// Emit stamps and records an event and broadcasts it.
func (h *Hub) Emit(e Event) {
	h.mu.Lock()
	h.seq++
	e.Seq = h.seq
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	h.ring[h.next] = e
	h.next = (h.next + 1) % len(h.ring)
	if h.next == 0 {
		h.full = true
	}
	h.broadcastLocked(Message{Event: &e})
	h.mu.Unlock()
}

// PublishState stores and broadcasts a snapshot.
func (h *Hub) PublishState(s *State) {
	h.mu.Lock()
	h.latest = s
	h.broadcastLocked(Message{State: s})
	h.mu.Unlock()
}

// Latest returns the most recent snapshot (nil before the first tick).
func (h *Hub) Latest() *State {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.latest
}

func (h *Hub) broadcastLocked(m Message) {
	for ch := range h.subs {
		select {
		case ch <- m:
		default:
		}
	}
}

// Since returns events with Seq > after, oldest first, at most limit.
func (h *Hub) Since(after uint64, limit int) []Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	var all []Event
	if h.full {
		all = append(all, h.ring[h.next:]...)
	}
	all = append(all, h.ring[:h.next]...)
	out := make([]Event, 0, len(all))
	for _, e := range all {
		if e.Seq > after {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Subscribe returns a channel and a cancel func.
func (h *Hub) Subscribe() (<-chan Message, func()) {
	ch := make(chan Message, 256)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.subs[ch]; ok {
			delete(h.subs, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}
