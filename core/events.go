package core

import (
	"sync"

	"github.com/NovelAI/luns/core/api"
)

// bus fans events out to subscribers. Each subscriber has an unbounded queue,
// so a slow subscriber never blocks core and never loses events.
type bus struct {
	mu     sync.Mutex
	nextID int
	subs   map[int]*subscriber
}

type subscriber struct {
	mu     sync.Mutex
	queue  []api.Event
	wake   chan struct{}
	out    chan api.Event
	closed chan struct{}
}

func newBus() *bus {
	return &bus{subs: map[int]*subscriber{}}
}

func (b *bus) subscribe() (<-chan api.Event, func()) {
	s := &subscriber{
		wake:   make(chan struct{}, 1),
		out:    make(chan api.Event),
		closed: make(chan struct{}),
	}
	b.mu.Lock()
	id := b.nextID
	b.nextID++
	b.subs[id] = s
	b.mu.Unlock()
	go s.pump()
	var once sync.Once
	return s.out, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.mu.Unlock()
			close(s.closed)
		})
	}
}

func (s *subscriber) pump() {
	defer close(s.out)
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.mu.Unlock()
			select {
			case <-s.wake:
				continue
			case <-s.closed:
				return
			}
		}
		ev := s.queue[0]
		s.queue[0] = api.Event{}
		s.queue = s.queue[1:]
		s.mu.Unlock()
		select {
		case s.out <- ev:
		case <-s.closed:
			return
		}
	}
}

func (b *bus) publish(ev api.Event) {
	b.mu.Lock()
	subs := make([]*subscriber, 0, len(b.subs))
	for _, s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.Unlock()
	for _, s := range subs {
		s.mu.Lock()
		s.queue = append(s.queue, ev)
		s.mu.Unlock()
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}
