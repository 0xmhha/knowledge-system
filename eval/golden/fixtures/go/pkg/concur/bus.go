package concur

import (
	"context"
	"sync/atomic"
)

// Event represents an asynchronous domain event routed through Bus.
type Event struct {
	Kind string
	Seq  uint64
}

// Bus aliases an unbuffered event channel in a struct field (GT-GO-15).
type Bus struct {
	events chan Event
}

// NewBus allocates an unbuffered event channel and stores it in Bus.events.
func NewBus() *Bus {
	ch := make(chan Event)
	return &Bus{events: ch}
}

// EventProducer publishes events onto the shared Bus.
type EventProducer struct {
	bus *Bus
}

// NewEventProducer constructs an EventProducer bound to bus.
func NewEventProducer(bus *Bus) *EventProducer {
	return &EventProducer{bus: bus}
}

// Publish sends ev into the aliased bus.events channel.
func (p *EventProducer) Publish(ev Event) {
	p.bus.events <- ev
}

// Worker consumes events from Bus.events and dispatches handleEvent.
type Worker struct {
	bus     *Bus
	handled atomic.Int64
}

// NewWorker constructs a Worker listening on bus.
func NewWorker(bus *Bus) *Worker {
	return &Worker{bus: bus}
}

// Loop reads events from bus.events until ctx is cancelled.
func (w *Worker) Loop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-w.bus.events:
			w.handleEvent(ev)
		}
	}
}

func (w *Worker) handleEvent(ev Event) {
	if ev.Kind != "" {
		w.handled.Add(1)
	}
}

// Handled returns the total number of non-empty events processed.
func (w *Worker) Handled() int64 {
	return w.handled.Load()
}
