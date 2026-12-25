package power

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// Idle sleep is allowed at once; a sleep waits for its answer; a wake is told
// once and only after a sleep. Mutations: allow a sleep before the answer; tell
// a wake without a sleep.
func TestMessages(t *testing.T) {
	var allowed []uintptr
	n := &notices{out: make(chan Event, 4), allow: func(id uintptr) { allowed = append(allowed, id) }}
	n.message(hasPoweredOn, 0)
	n.message(canSleep, 1)
	n.message(willSleep, 2)
	if got := fmt.Sprint(allowed, len(n.out)); got != "[1] 1" {
		t.Fatalf("allowed and events = %s, want the idle sleep allowed and the sleep waiting", got)
	}
	if e := <-n.out; e.Awake {
		t.Fatal("a sleep reads as awake")
	} else if e.Answer(); fmt.Sprint(allowed) != "[1 2]" {
		t.Fatalf("allowed = %v after the answer", allowed)
	}
	n.message(hasPoweredOn, 0)
	n.message(hasPoweredOn, 0)
	if len(n.out) != 1 || !(<-n.out).Awake {
		t.Fatal("want one wake")
	}
}

// Without the wake notice, the system's own state ends the sleep; not in the
// first minute, when the screen may still be on, nor in a maintenance wake.
// Mutations: no look at the state; look at once; ignore the state.
func TestAMissedWakeNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		full := true
		n := &notices{out: make(chan Event, 4), allow: func(uintptr) {}, full: func() bool { return full }}
		n.message(willSleep, 1)
		<-n.out
		look := func(d time.Duration) int {
			for range d / lookEvery {
				time.Sleep(lookEvery)
				n.look()
			}
			return len(n.out)
		}
		if look(settle-lookEvery) != 0 {
			t.Fatal("awake before the machine could go to sleep")
		}
		full = false
		if look(time.Hour) != 0 {
			t.Fatal("a maintenance wake reads as awake")
		}
		full = true
		if look(lookEvery) != 1 || !(<-n.out).Awake {
			t.Fatal("still asleep in a full wake")
		}
	})
}
