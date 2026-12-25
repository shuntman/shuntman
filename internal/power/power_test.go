package power

import (
	"fmt"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// rig is a notices with a system state to set, and what it told the pool.
type rig struct {
	notices
	fully, known, awake bool
	allowed             []uintptr
}

func newRig() *rig {
	r := &rig{fully: true, known: true, awake: true}
	r.out, r.log = make(chan Event, 1), slog.New(slog.DiscardHandler)
	r.setAwake = func(awake bool) { r.awake = awake }
	r.allow = func(id uintptr) { r.allowed = append(r.allowed, id) }
	r.full = func() (bool, bool) { return r.fully, r.known }
	return r
}

// Idle sleep is allowed at once; a sleep waits for its answer; a wake is told
// only after a sleep. Mutations: allow a sleep before the answer; tell a wake
// without a sleep.
func TestMessages(t *testing.T) {
	r := newRig()
	r.message(hasPoweredOn, 0)
	r.message(canSleep, 1)
	if got := fmt.Sprint(r.allowed, len(r.out)); got != "[1] 0" {
		t.Fatalf("allowed and events = %s, want the idle sleep allowed and no wake", got)
	}
	r.message(willSleep, 2)
	if got := fmt.Sprint(r.allowed, r.awake); got != "[1] false" {
		t.Fatalf("allowed and awake = %s before the answer", got)
	}
	if (<-r.out).Answer(); fmt.Sprint(r.allowed) != "[1 2]" {
		t.Fatalf("allowed = %v after the answer", r.allowed)
	}
}

// While nobody reads, each sleep is still let go within 5 s, once, and the
// newest event is left to read. Mutations: no bound; events that queue up.
func TestAStuckReaderDoesNotHoldUpTheMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig()
		for id := range uintptr(3) {
			r.message(willSleep, id)
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if len(r.allowed) != int(id)+1 {
				t.Fatalf("allowed = %v five seconds after sleep %d", r.allowed, id)
			}
			r.message(hasPoweredOn, 0)
		}
		if !(<-r.out).Awake {
			t.Fatal("the event left is not the newest")
		}
	})
}

// Without the wake notice, the system's own state ends the sleep; not in the
// first minute, when the screen may still be on, nor in a maintenance wake.
// Mutations: no look at the state; look at once; ignore the state.
func TestAMissedWakeNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig()
		r.message(willSleep, 1)
		look := func(d time.Duration) bool {
			for range d / lookEvery {
				time.Sleep(lookEvery)
				r.look()
			}
			return r.awake
		}
		if look(50 * time.Second) {
			t.Fatal("awake before the machine could go to sleep")
		}
		r.fully = false
		if look(time.Hour) {
			t.Fatal("a maintenance wake reads as awake")
		}
		r.fully = true
		if !look(lookEvery) || !(<-r.out).Awake {
			t.Fatal("still asleep in a full wake")
		}
	})
}

// A pool started in a maintenance wake starts asleep, until a look finds a full
// wake; an unreadable state is no sleep. Mutations: no look at the start; take
// unreadable for asleep.
func TestStartInAMaintenanceWake(t *testing.T) {
	r := newRig()
	r.fully, r.known = false, false
	if r.start(); !r.awake {
		t.Fatal("an unreadable state keeps the machine out")
	}
	r.known = true
	if r.start(); r.awake {
		t.Fatal("a maintenance wake at the start reads as awake")
	}
	r.fully = true
	if r.look(); !r.awake {
		t.Fatal("still asleep in a full wake")
	}
}
