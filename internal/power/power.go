// Package power tells the pool when the machine goes to sleep and when it has
// fully woken. Only macOS announces it (Watch); elsewhere there are no events.
package power

import (
	"sync"
	"time"
)

// Event is one change. The machine waits up to 30 s for the Answer to a sleep;
// every event is to be answered.
type Event struct {
	Awake  bool
	Answer func()
}

// IOKit's messages to a program registered for the system's power
// (IOMessage.h). macOS sends hasPoweredOn at a full wake or a sleep called off,
// and none at a maintenance wake, which turns no screen on.
const (
	canSleep     = 0xe0000270
	willSleep    = 0xe0000280
	hasPoweredOn = 0xe0000300
)

// In case hasPoweredOn never comes, the system's own state is looked at every
// lookEvery while asleep, from settle after the notice on: until then it may
// still be the state before the sleep. Neither runs while the machine sleeps.
const lookEvery, settle = 10 * time.Second, time.Minute

type notices struct {
	out   chan Event
	allow func(id uintptr) // lets the sleep announced with id go on
	full  func() bool      // whether the machine is fully awake now

	mu     sync.Mutex
	asleep bool
	since  time.Time
}

func (n *notices) message(kind uint32, id uintptr) {
	switch kind {
	case canSleep:
		n.allow(id)
	case willSleep:
		n.mu.Lock()
		n.asleep, n.since = true, time.Now()
		n.mu.Unlock()
		n.out <- Event{Answer: func() { n.allow(id) }}
	case hasPoweredOn:
		n.wake(0)
	}
}

// wake ends a sleep announced at least after ago.
func (n *notices) wake(after time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.asleep && time.Since(n.since) >= after {
		n.asleep = false
		n.out <- Event{Awake: true, Answer: func() {}}
	}
}

func (n *notices) look() {
	n.mu.Lock()
	due := n.asleep && time.Since(n.since) >= settle
	n.mu.Unlock()
	if due && n.full() {
		n.wake(settle)
	}
}
