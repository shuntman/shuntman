// Package power tells the pool when the machine goes to sleep and when it has
// fully woken. Only macOS announces it (Watch); elsewhere there are no events.
package power

import (
	"log/slog"
	"sync"
	"time"
)

// Event is one change; every event is to be answered. The machine waits for
// the Answer to a sleep, answerWithin at most.
type Event struct {
	Awake  bool
	Answer func()
}

// answerWithin bounds what a person closing the lid waits for this program,
// whatever a lock, gh or the network does. macOS itself would wait 30 s.
const answerWithin = 5 * time.Second

// IOKit's messages to a program registered for the system's power
// (IOMessage.h). macOS sends hasPoweredOn at a full wake or a sleep called off,
// and none at a maintenance wake, which turns no screen on.
const (
	canSleep     = 0xe0000270
	willSleep    = 0xe0000280
	hasPoweredOn = 0xe0000300
)

// In case hasPoweredOn never comes, the system's own state is looked at every
// lookEvery while asleep, and counts from settle after the notice on: until
// then it may still be the state before the sleep. Neither runs while the
// machine sleeps.
const lookEvery, settle = 10 * time.Second, time.Minute

type notices struct {
	out      chan Event // the newest event not read yet
	setAwake func(awake bool)
	log      *slog.Logger
	allow    func(id uintptr)          // lets the sleep announced with id go on
	full     func() (full, known bool) // whether the machine is fully awake now

	mu     sync.Mutex
	asleep bool
	since  time.Time
}

func (n *notices) message(kind uint32, id uintptr) {
	switch kind {
	case canSleep:
		n.allow(id)
	case willSleep:
		answer := sync.OnceFunc(func() { n.allow(id) })
		time.AfterFunc(answerWithin, answer) // before anything that could hold it up
		n.sleep(time.Now(), answer, "notice")
	case hasPoweredOn:
		n.wake(0, "notice")
	}
}

// start takes a machine in a maintenance wake for asleep: no notice says so.
func (n *notices) start() {
	if full, known := n.full(); known && !full {
		n.sleep(time.Time{}, func() {}, "state")
	}
}

func (n *notices) sleep(since time.Time, answer func(), by string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.asleep, n.since = true, since
	n.tell(Event{Answer: answer}, by)
}

// wake ends a sleep announced at least after ago.
func (n *notices) wake(after time.Duration, by string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.asleep && time.Since(n.since) >= after {
		n.asleep = false
		n.tell(Event{Awake: true, Answer: func() {}}, by)
	}
}

// tell never blocks: an event nobody has read yet gives way. n.mu is held.
func (n *notices) tell(e Event, by string) {
	n.setAwake(e.Awake)
	select {
	case <-n.out:
	default:
	}
	n.out <- e
	n.log.Info("power", "awake", e.Awake, "by", by)
}

func (n *notices) look() {
	n.mu.Lock()
	asleep := n.asleep
	n.mu.Unlock()
	if !asleep {
		return
	}
	if full, _ := n.full(); full {
		n.wake(settle, "state")
	}
}
