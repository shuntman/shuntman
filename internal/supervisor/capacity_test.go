package supervisor

import (
	"testing"
	"time"

	"github.com/shuntman/shuntman/internal/fakeactions"
	"github.com/shuntman/shuntman/internal/runner"
)

// Each listener advertises the slots its project could use: the free slots
// plus the project's own runners. Two projects share two slots; while alpha's
// runners hold both, beta advertises none, so GitHub assigns beta no job the
// Mac has no slot for, and it gets one back when a slot frees.
func TestCapacityFollowsTheFreeSlots(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha", "beta")
	h.start()
	h.eventually("both advertise 2", func() bool {
		return h.actions.Capacity(alphaSet) == "2" && h.actions.Capacity(betaSet) == "2"
	})
	h.actions.Assign(alphaSet, 2)
	img := h.imageOf("alpha")
	h.eventually("two alpha runners", func() bool { return len(h.docker.runners(img)) == 2 })
	h.eventually("beta advertises 0, alpha 2", func() bool {
		return h.actions.Capacity(betaSet) == "0" && h.actions.Capacity(alphaSet) == "2"
	})
	r := h.docker.runners(img)[0]
	h.actions.Started(alphaSet, r)
	h.actions.Completed(alphaSet, r)
	h.delivered(alphaSet)
	h.docker.exit(r)
	h.eventually("beta advertises 1 once a slot frees", func() bool { return h.actions.Capacity(betaSet) == "1" })
	if got := h.actions.Capacity(alphaSet); got != "2" {
		t.Fatalf("alpha advertises %s with one runner and one free slot, want 2", got)
	}
}

// A drain advertises 0, and a slot that frees while it waits does not raise
// it.
func TestCapacityStaysZeroWhileDraining(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	h.actions.Assign(alphaSet, 2)
	img := h.imageOf("alpha")
	h.eventually("two runners", func() bool { return len(h.docker.runners(img)) == 2 })
	rs := h.docker.runners(img)
	for _, r := range rs {
		h.actions.Started(alphaSet, r)
	}
	h.delivered(alphaSet)
	h.cancel()
	h.eventually("capacity 0 while the drain waits", func() bool { return h.actions.Capacity(alphaSet) == "0" })
	h.actions.Completed(alphaSet, rs[0])
	h.docker.exit(rs[0])
	time.Sleep(10 * fakeactions.DefaultPoll)
	if got := h.actions.Capacity(alphaSet); got != "0" {
		t.Fatalf("a draining listener advertises %s after a slot freed, want 0", got)
	}
	h.actions.Completed(alphaSet, rs[1])
	h.docker.exit(rs[1])
	if err := h.wait(defaultWait); err != nil {
		t.Fatal(err)
	}
}

// A survivor's job counts among its project's assigned jobs, and its slot is
// the project's: alpha advertises it, beta does not.
func TestCapacityCountsTheProjectsSurvivors(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha", "beta")
	labels := instanceLabels("main", survivorA)
	labels[runner.LabelProject] = "alpha"
	h.docker.add(survivorA, labels)
	h.start()
	h.eventually("alpha advertises 2, beta 1", func() bool {
		return h.actions.Capacity(alphaSet) == "2" && h.actions.Capacity(betaSet) == "1"
	})
	h.docker.exit(survivorA)
	h.eventually("beta advertises 2 once the survivor exits", func() bool { return h.actions.Capacity(betaSet) == "2" })
}

// The last free slot taken, then given back, each wake the heartbeat, so the
// other machines hear within wakeGap. Mutation: dropping the send in
// capacities.
func TestFreeSlotsCrossingZeroWakesTheHeartbeat(t *testing.T) {
	h := newHarness(t, 1, 1000, "alpha")
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	woken := func(what string) {
		t.Helper()
		select {
		case <-h.sup.Wake():
		case <-time.After(5 * time.Second):
			t.Fatalf("no wake once the last slot was %s", what)
		}
	}
	h.actions.Assign(alphaSet, 1)
	woken("taken")
	h.actions.ClearBusy()
	h.eventually("a runner", func() bool { return len(h.docker.runners(h.imageOf("alpha"))) == 1 })
	h.docker.exitAll()
	woken("freed")
}

// Asleep, every class advertises 0, its own running job or not; awake again,
// its slots. Mutations: advertise without the asleep check;
// a health that does not say so.
func TestCapacityIsZeroWhileAsleep(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.start()
	is := func(container, docker string) func() bool {
		return func() bool {
			return h.actions.Capacity(alphaSet) == container && h.actions.Capacity(alphaDockerSet) == docker
		}
	}
	h.eventually("awake", is("2", "1"))
	if q := h.sup.Snapshot().Quota; q == nil || q.Left != 7 || q.ResetUnix <= h.clock.Now().Unix() {
		t.Fatalf("quota %+v, want the client's", q)
	}
	h.actions.Assign(alphaSet, 1)
	h.eventually("a runner", func() bool { return len(h.docker.runners(h.imageOf("alpha"))) == 1 })
	h.sup.SetAwake(false)
	h.eventually("asleep", is("0", "0"))
	why := func(want string) {
		t.Helper()
		ps := h.sup.Snapshot().Projects
		if len(ps) != 2 || ps[0].NoNewJobs != want || ps[1].NoNewJobs != want {
			t.Fatalf("both classes: %+v, want %q", ps, want)
		}
	}
	why("this machine is asleep, or not fully awake yet")
	h.sup.SetAwake(true)
	h.eventually("awake again", is("2", "1"))
	why("")
}

// A change of the capacity reaches GitHub at once, not when the open poll
// returns, and the listener goes on: a job assigned after it is taken. Mutation:
// the session without promptSession.
func TestCapacityChangeEndsTheOpenPoll(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.actions.HoldPolls(time.Minute)
	h.start()
	is := func(want string) func() bool { return func() bool { return h.actions.Capacity(alphaSet) == want } }
	h.eventually("awake", is("2"))
	h.sup.SetAwake(false)
	h.eventually("asleep", is("0"))
	h.sup.SetAwake(true)
	h.eventually("awake again", is("2"))
	h.actions.Assign(alphaSet, 1)
	h.eventually("a runner", func() bool { return len(h.docker.runners(h.imageOf("alpha"))) == 1 })
	if h.logged("the listener stopped") {
		t.Error("ending the poll stopped the listener")
	}
}

// While GitHub throttles the polls, a change of the capacity waits out its
// Retry-After. Mutation: ending the poll all the same.
func TestCapacityChangeWaitsOutARetryAfter(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.clientOpts = nil // the pool's own retry policy
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	h.actions.ThrottlePolls("2")
	time.Sleep(20 * fakeactions.DefaultPoll)
	n := h.actions.Polls(alphaSet)
	for i := range 10 {
		h.sup.SetAwake(i%2 == 1)
		time.Sleep(20 * time.Millisecond)
	}
	if got := h.actions.Polls(alphaSet) - n; got > 1 {
		t.Fatalf("%d polls within the Retry-After, want none but its own", got)
	}
}

// With no slot free the reason names the class's own slots, and the cap on jobs
// where it can be the cause: status's header counts container slots alone.
// Mutations: the container's words for a docker VM; the cap left out.
func TestHealthSaysWhichSlotsAreFull(t *testing.T) {
	for _, limit := range []int{0, 1} {
		h := newHarness(t, 2, 1000, "alpha")
		h.withDocker("alpha")
		h.settings = &fakeSettings{max: limit, vms: 1}
		h.start()
		h.eventually("both classes healthy", func() bool {
			ps := h.sup.Snapshot().Projects
			return len(ps) == 2 && ps[0].Healthy && ps[1].Healthy
		})
		if !h.sup.vmSlots.TryAcquire() {
			t.Fatal("no VM slot")
		}
		container, docker := "", "no docker VM slot is free"
		if limit > 0 {
			const shared = " (docker VMs and containers share the cap on jobs)"
			container, docker = "no slot is free"+shared, docker+shared
		}
		if ps := h.sup.Snapshot().Projects; ps[0].NoNewJobs != container || ps[1].NoNewJobs != docker {
			t.Errorf("at most %d jobs: %q and %q, want %q and %q", limit, ps[0].NoNewJobs, ps[1].NoNewJobs, container, docker)
		}
		h.sup.vmSlots.Release()
	}
}
