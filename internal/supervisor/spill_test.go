package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shuntman/shuntman/internal/admit"
	"github.com/shuntman/shuntman/internal/github"
	"github.com/shuntman/shuntman/internal/order"
)

const alphaTiedSet = "alpha-local-arm64-examplemac"

// The gate's rules, one a row: BETA has 3 free slots and robosled memory for
// one job, unless the row says otherwise. Each row reddens when its rule is
// dropped from offer or available. An offer of none says why, and only that.
func TestOffer(t *testing.T) {
	const now = 1_000_000
	first, last := order.Order{SetMS: 1, Machines: []string{"ALPHA", "BETA"}}, order.Order{SetMS: 1, Machines: []string{"BETA", "ALPHA"}}
	peers := func(name, arch string, age int64, free int) []peer {
		return []peer{{machine: "BETA", arch: "arm64", epoch: now, free: 3}, {machine: name, arch: arch, epoch: now - age, free: free}}
	}
	const earlier, memory = "ALPHA comes before this machine in the order and has room", "robosled has no room for one more job now, and another machine has room"
	for _, c := range []struct {
		name  string
		order order.Order
		arch  string // the tied project's
		peers []peer
		room  int
		want  int
		why   string
	}{
		{"two_earlier", order.Order{SetMS: 1, Machines: []string{"ALPHA", "DELTA", "BETA"}}, "", append(peers("DELTA", "arm64", 0, 1), peers("ALPHA", "arm64", 0, 1)...), 1, 0, earlier},
		{"earlier_with_room", first, "", peers("ALPHA", "arm64", 0, 1), 1, 0, earlier},
		{"earlier_of_the_other_architecture", first, "", peers("ALPHA", "amd64", 0, 1), 1, 0, earlier},
		{"earlier_240_s_old", first, "", peers("ALPHA", "arm64", 240, 1), 1, 0, earlier},
		{"earlier_241_s_old", first, "", peers("ALPHA", "arm64", 241, 1), 1, 3, ""},
		{"earlier_30_s_ahead", first, "", peers("ALPHA", "arm64", -30, 1), 1, 0, earlier},
		{"earlier_31_s_ahead", first, "", peers("ALPHA", "arm64", -31, 1), 1, 3, ""},
		{"earlier_withdrawn", first, "", peers("ALPHA", "arm64", now, 1), 1, 3, ""},
		{"earlier_full", first, "", peers("ALPHA", "arm64", 0, 0), 1, 3, ""},
		{"later_with_room_and_room_for_one_here", last, "", peers("ALPHA", "arm64", 0, 1), 1, 1, ""},
		{"later_with_room_and_none_here", last, "", peers("ALPHA", "arm64", 0, 1), 0, 0, memory},
		{"no_order_and_room_for_one_here", order.Order{}, "", peers("ALPHA", "arm64", 0, 1), 1, 1, ""},
		{"no_order_and_none_here", order.Order{}, "", peers("ALPHA", "arm64", 0, 1), 0, 0, memory},
		{"cleared_order_and_room_here", order.Order{SetMS: 2}, "", peers("ALPHA", "arm64", 0, 1), 3, 3, ""},
		{"no_room_anywhere", last, "", peers("ALPHA", "arm64", 0, 0), 0, 3, ""},
		{"unlisted_come_after", first, "", peers("DELTA", "arm64", 0, 1), 3, 3, ""},
		{"unlisted_by_name", order.Order{SetMS: 1, Machines: []string{"GAMMA"}}, "", peers("ALPHA", "arm64", 0, 1), 1, 0, earlier},
		{"tied_and_the_other_architecture", first, "arm64", peers("ALPHA", "amd64", 0, 1), 0, 3, ""},
		{"tied_and_its_own_architecture", first, "arm64", peers("ALPHA", "arm64", 0, 1), 1, 0, earlier},
	} {
		if got, why := offer(c.order, "BETA", c.arch, c.peers, c.room, 3, now); got != c.want || why != c.why {
			t.Errorf("%s: %d new jobs, %q; want %d, %q", c.name, got, why, c.want, c.why)
		}
	}
}

// A healthy repository that leaves its jobs to another machine says so, and
// that it still takes the jobs only it can run. A free machine says nothing.
// A failed image build, with the runners on the older image, hides neither.
// Mutation: the reason of every scale set but the first.
func TestHealthSaysWhyNoNewJobIsTaken(t *testing.T) {
	h := spillHarness(t, 1000, "ALPHA", "EXAMPLEMAC")
	var beat atomic.Value
	beat.Store("0 2 0 arm64")
	h.gh.variables = func(string) (map[string]string, error) {
		return map[string]string{"SHUNTMAN_HB_ALPHA": strings.Replace(beat.Load().(string), "now", fmt.Sprint(h.clock.Now().Unix()), 1)}, nil
	}
	h.start()
	const held = "ALPHA comes before this machine in the order and has room"
	for _, c := range []struct{ beat, want string }{
		{"0 2 0 arm64", ""}, {"now 2 2 arm64", held}, {"now 2 2 amd64", held + "; jobs tied to arm64 still come here"}, {"now 2 0 arm64", ""},
	} {
		beat.Store(c.beat)
		h.eventually(fmt.Sprintf("%s: %q", c.beat, c.want), func() bool {
			p, _ := h.health(alphaRepo)
			return p.Healthy && p.NoNewJobs == c.want
		})
	}
	beat.Store("now 2 2 arm64")
	h.sup.mu.Lock()
	pr := h.sup.projects[alphaRepo]
	h.sup.mu.Unlock()
	h.eventually("the image's fault and the order", func() bool {
		pr.mu.Lock()
		pr.imgErr = "boom" // the next discovery pass clears it
		pr.mu.Unlock()
		p, _ := h.health(alphaRepo)
		return p.Class == "image" && p.NoNewJobs == held
	})
}

// spillHarness serves alpha on EXAMPLEMAC with two slots; machines, if any, is
// the order set on it.
func spillHarness(t *testing.T, factor time.Duration, machines ...string) *harness {
	h := newHarness(t, 2, factor, "alpha")
	if len(machines) > 0 {
		h.setOrder(machines...)
	}
	return h
}

func (h *harness) setOrder(machines ...string) order.Order {
	h.t.Helper()
	o, err := order.Store(h.stateDir, machines, h.clock.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	return o
}

// alphaHasRoom answers a fresh heartbeat of ALPHA with room.
func (h *harness) alphaHasRoom(string) (map[string]string, error) {
	return map[string]string{"SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 1 arm64", h.clock.Now().Unix())}, nil
}

func (h *harness) advertises(set, want string) {
	h.t.Helper()
	h.eventually(set+" advertises "+want, func() bool { return h.actions.Capacity(set) == want })
}

// ALPHA, first in the order, is passed over while it is full, asleep or gone,
// and is first again as soon as it is back: nobody writes the order for that.
// Mutation: an order published again whenever a machine's state changes.
func TestSpillPassesOverAMachineThatIsNotThere(t *testing.T) {
	h := spillHarness(t, 1000)
	set := order.Order{SetMS: h.clock.Now().UnixMilli(), Machines: []string{"ALPHA", "EXAMPLEMAC"}}
	var beat atomic.Value
	beat.Store("0 2 0 arm64")
	h.gh.variables = func(string) (map[string]string, error) {
		return map[string]string{
			order.VarName:       set.Var(),
			"SHUNTMAN_HB_ALPHA": strings.Replace(beat.Load().(string), "now", fmt.Sprint(h.clock.Now().Unix()), 1),
		}, nil
	}
	h.start()
	for _, c := range []struct{ beat, want string }{
		{"0 2 0 arm64", "2"}, {"now 2 2 arm64", "0"}, {"now 2 0 arm64", "2"}, {"now 2 1 amd64", "0"},
		{"0 2 0 arm64", "2"}, {"now 2 2 arm64", "0"},
	} {
		beat.Store(c.beat)
		h.advertises(alphaSet, c.want)
	}
	if s := h.gh.sets(); len(s) != 0 {
		t.Fatalf("variables written: %q, want none", s)
	}
}

// An order set here is published where the repository's is older, missing or
// malformed, and gives way to a later one. A new one goes out before the next
// minute's read. Mutations: publishing whatever is set here; waiting for the
// minute.
func TestSpillPublishesTheLaterOrder(t *testing.T) {
	h := spillHarness(t, 100)
	mine := h.setOrder("BETA")
	later := order.Order{SetMS: mine.SetMS + 1, Machines: []string{"ALPHA", "EXAMPLEMAC"}}
	var theirs atomic.Value
	theirs.Store(later.Var())
	h.gh.variables = func(full string) (map[string]string, error) {
		vars, err := h.alphaHasRoom(full)
		vars[order.VarName] = theirs.Load().(string)
		return vars, err
	}
	h.start()
	h.advertises(alphaSet, "0")
	if s := h.gh.sets(); len(s) != 0 {
		t.Fatalf("an older order was published: %q", s)
	}
	reads := h.gh.reads(alphaRepo)
	next := h.setOrder("EXAMPLEMAC", "ALPHA")
	h.advertises(alphaSet, "2")
	if s := h.gh.sets(); len(s) == 0 || s[0] != alphaRepo+" SHUNTMAN_ORDER="+next.Var() {
		t.Fatalf("published %q, want %q", s, next.Var())
	}
	if n := h.gh.reads(alphaRepo) - reads; n > 2 {
		t.Fatalf("%d reads until it was published, want the next tick's", n)
	}
	theirs.Store("not an order")
	n := len(h.gh.sets())
	h.eventually("a malformed one replaced", func() bool { return len(h.gh.sets()) > n })
}

// Room for one job of three free slots, and room elsewhere: one job is taken,
// and a second that arrives with it is left to the other machine, though
// robosled's last status, from before the first, still shows room for one. With
// no room elsewhere every free slot is offered. Mutations: the free slots in
// place of room in offer; free without the runners robosled does not know of.
func TestSpillTakesNoMoreThanItsMemoryHolds(t *testing.T) {
	h := newHarness(t, 3, 100, "alpha")
	var full atomic.Bool
	h.gh.variables = func(name string) (map[string]string, error) {
		if full.Load() {
			return nil, nil
		}
		return h.alphaHasRoom(name)
	}
	h.robosled.AutoAdmit = false
	set := h.withRobosled(`{"mem":{"admits_mib":0}}`)
	h.start()
	h.advertises(alphaSet, "0")
	set(fmt.Sprintf(`{"mem":{"admits_mib":%d}}`, h.sup.memoryPerJob()>>20))
	h.advertises(alphaSet, "1")
	h.actions.Assign(alphaSet, 1)
	req := h.robosled.next(t)
	h.delivered(alphaSet)
	for polls := h.actions.Polls(alphaSet); h.actions.Polls(alphaSet) < polls+5; time.Sleep(time.Millisecond) {
		if c := h.actions.Capacity(alphaSet); c != "1" {
			t.Fatalf("advertises %s with one job taken and room for one, want 1: no second", c)
		}
	}
	req.admit(admit.Grant{Hold: "h-1"})
	h.advertises(alphaSet, "2") // robosled counts the first, and has room for one more
	set(`{"mem":{"admits_mib":0}}`)
	h.advertises(alphaSet, "1")
	full.Store(true)
	h.advertises(alphaSet, "3")
}

// Jobs tied to arm64 have a scale set of their own, which an idle amd64 machine
// earlier in the order does not hold back, and an arm64 one does. Its runners
// use the repository's image, and its health is the repository's. Mutations:
// both labels on one scale set; the tied project judged by every machine.
func TestTiedJobsWaitForNoOtherArchitecture(t *testing.T) {
	h := spillHarness(t, 1000, "ALPHA", "EXAMPLEMAC")
	var arch atomic.Value
	arch.Store("amd64")
	h.gh.variables = func(string) (map[string]string, error) {
		return map[string]string{"SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 2 %s", h.clock.Now().Unix(), arch.Load())}, nil
	}
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	for set, want := range map[string]string{alphaSet: "alpha-examplemac alpha-local", alphaTiedSet: alphaTiedSet + " alpha-local-arm64"} {
		if got := strings.Join(labelNames(h.actions.ScaleSet(set)), " "); got != want {
			t.Errorf("%s has the labels %q, want %q", set, got, want)
		}
	}
	h.advertises(alphaSet, "0")
	h.advertises(alphaTiedSet, "2")
	h.actions.Assign(alphaTiedSet, 1)
	h.eventually("a tied runner on the repository's image", func() bool { return len(h.docker.runners(h.imageOf("alpha"))) == 1 })
	arch.Store("arm64")
	h.advertises(alphaTiedSet, "1") // its own runner, nothing new
}

// While the tied listener alone is down the repository is unhealthy, and its
// heartbeat withdrawn; it is healthy again as soon as that listener is back.
// Mutations: the health of the first scale set alone; a scale set that stays
// down once it was.
func TestTheTiedListenerDownAndBack(t *testing.T) {
	h := spillHarness(t, 1000)
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	release := h.actions.GateSessions()
	defer release() // a failure must not leave the pool waiting
	h.actions.RemoveScaleSet(alphaTiedSet)
	h.eventually("alpha unhealthy", func() bool { return !h.healthy(alphaRepo) })
	if !h.actions.SessionOpen(alphaSet) {
		t.Fatal("the other listener is down too")
	}
	release()
	h.eventually("alpha healthy again", func() bool { return h.healthy(alphaRepo) })
}

// The tied jobs of a repository served again after a gap run in its image of now.
// Mutation: a tied scale set that outlives the project it was made with.
func TestTiedJobsFollowTheRepositoryServedAgain(t *testing.T) {
	h := spillHarness(t, 1000)
	h.start()
	h.eventually("alpha healthy", func() bool { return h.healthy(alphaRepo) })
	h.gh.edit(func() { h.gh.repos[alphaRepo].recheckErr = github.ErrNotFound })
	h.actions.FailNextGets(1)
	h.eventually("alpha left", func() bool { return h.actions.ScaleSet(alphaSet) == nil })
	next := "example.invalid/alpha@sha256:" + strings.Repeat("f", 64)
	h.setImage("alpha", next)
	h.gh.edit(func() { h.gh.repos[alphaRepo].recheckErr = nil })
	h.eventually("alpha served again", func() bool { return h.healthy(alphaRepo) })
	h.actions.Assign(alphaTiedSet, 1)
	h.eventually("a tied runner in the new image", func() bool { return len(h.docker.runners(next)) == 1 })
}

// An order that cannot be published is not followed here either: two machines
// on different orders could each leave a job to the other. The health says why,
// and the log once, until it is out. Mutations: following it before it is out;
// a warning for every attempt; a reason that stays.
func TestSpillFollowsAnOrderOnceItIsOut(t *testing.T) {
	h := spillHarness(t, 1000, "ALPHA", "EXAMPLEMAC")
	h.gh.variables = h.alphaHasRoom
	h.gh.setErr = errors.New("github: server error")
	h.start()
	h.eventually("three attempts", func() bool { return len(h.gh.sets()) >= 3 })
	if c := h.actions.Capacity(alphaSet); c != "2" {
		t.Fatalf("advertises %s by an order no other machine has, want 2", c)
	}
	if p, _ := h.health(alphaRepo); !p.Healthy || p.OrderError != "publishing the machine order set here failed, and no machine follows it until it is out: github: server error" {
		t.Fatalf("health %+v, want healthy with the reason", p)
	}
	if l := h.linesWith("the machine order set here is not known to be published"); len(l) != 1 {
		t.Fatalf("%d warnings for %d attempts, want 1", len(l), len(h.gh.sets()))
	}
	h.gh.edit(func() { h.gh.setErr = nil })
	h.advertises(alphaSet, "0")
	h.eventually("no reason left", func() bool { p, _ := h.health(alphaRepo); return p.OrderError == "" })
}

const unread = "the repository's variables cannot be read, so the machine order set here can be neither checked nor published there: github: server error"

// After a restart the order may long be out while the first read fails: the
// health claims no more than that. Mutation: calling it unpublished.
func TestSpillDoesNotCallAPublishedOrderUnpublished(t *testing.T) {
	h := spillHarness(t, 1000)
	out := h.setOrder("ALPHA", "EXAMPLEMAC")
	var works atomic.Bool
	h.gh.variables = func(string) (map[string]string, error) {
		if !works.Load() {
			return nil, errors.New("github: server error")
		}
		return map[string]string{order.VarName: out.Var()}, nil
	}
	h.start()
	h.eventually("only the failed read is said", func() bool { p, _ := h.health(alphaRepo); return p.OrderError == unread })
	works.Store(true)
	h.eventually("nothing left to say", func() bool { p, _ := h.health(alphaRepo); return p.OrderError == "" })
	if s := h.gh.sets(); len(s) != 0 {
		t.Fatalf("published again: %q", s)
	}
}

// A failed read holds nothing back, and waits for the next minute. Mutation:
// reading on while the order set here is the later one.
func TestSpillReadErrorFallsOpen(t *testing.T) {
	h := spillHarness(t, 1000, "ALPHA")
	var failing atomic.Bool
	h.gh.variables = func(repo string) (map[string]string, error) {
		if failing.Load() {
			return nil, errors.New("github: server error")
		}
		return h.alphaHasRoom(repo)
	}
	h.start()
	h.advertises(alphaSet, "0")
	failing.Store(true)
	h.eventually("no machine is remembered", func() bool { return len(h.sup.Snapshot().Machines) == 0 })
	h.advertises(alphaSet, "2")
	if p, _ := h.health(alphaRepo); p.OrderError != "" {
		t.Fatalf("the published order is in doubt: %q", p.OrderError)
	}
	h.setOrder("ALPHA", "EXAMPLEMAC")
	n0, began := h.gh.reads(alphaRepo), h.clock.Now()
	h.eventually("the new order is not out", func() bool { p, _ := h.health(alphaRepo); return p.OrderError == unread })
	if l := h.linesWith("the machine order set here is not known to be published"); len(l) != 1 {
		t.Fatalf("%d warnings of the order, want 1", len(l))
	}
	h.eventually("six more reads", func() bool { return h.gh.reads(alphaRepo) >= n0+6 })
	if took := h.clock.Now().Sub(began); took < 4*spillEvery {
		t.Fatalf("six reads in %v, want one a minute beside the new order's", took)
	}
	if n := strings.Count(h.logs.String(), "reading the repository's variables failed"); n != 1 {
		t.Fatalf("the failure was logged %d times, want once", n)
	}
}

// The docker class publishes no heartbeat and is never held: with ALPHA first
// and with room, it advertises its VM slot, while the container class beside
// it advertises 0.
func TestSpillDockerClassNeverHeld(t *testing.T) {
	h := spillHarness(t, 1000, "ALPHA")
	h.withDocker("alpha")
	h.gh.variables = h.alphaHasRoom
	h.start()
	h.advertises(alphaSet, "0")
	h.eventually("several polls", func() bool { return h.actions.Polls(alphaDockerSet) >= 5 })
	if c := h.actions.Capacity(alphaDockerSet); c != "1" {
		t.Fatalf("the docker class advertises %s, want 1", c)
	}
}

// A probe's jobs carry its own label, which no other machine serves: an earlier
// machine's room does not hold it back. Mutation: starting the reader in probe
// mode advertises 0.
func TestSpillNeverHoldsAProbe(t *testing.T) {
	h := spillHarness(t, 1000, "ALPHA")
	h.cfg.Probe, h.cfg.OnlyRepo = true, alphaRepo
	h.gh.variables = h.alphaHasRoom
	h.start()
	const set = "probe-" + alphaSet
	h.eventually("several polls", func() bool { return h.actions.Polls(set) >= 5 })
	if n := h.gh.reads(alphaRepo); n != 0 || h.actions.Capacity(set) != "2" {
		t.Fatalf("%d reads, capacity %s; want none and 2", n, h.actions.Capacity(set))
	}
}

// A job this machine leaves to an earlier one is not stuck at GitHub.
// Mutation: counting a held project's free slots reports it.
func TestSpillHeldProjectReportsNoStuckJob(t *testing.T) {
	h := spillHarness(t, 1000, "ALPHA")
	h.gh.variables = h.alphaHasRoom
	h.gh.setQueued(alphaRepo, github.QueuedJob{RunURL: stuckRun, ID: 1, Name: "frontend",
		Labels: []string{"alpha-local"}, Created: h.clock.Now().Add(-time.Hour)})
	h.start()
	h.advertises(alphaSet, "0")
	time.Sleep(3 * (queuedAfter + queuedPoll) / 1000)
	if p, _ := h.health(alphaRepo); len(p.Stuck) != 0 {
		t.Fatalf("Stuck = %+v while an earlier machine has room; want none", p.Stuck)
	}
}

// An awake machine stays available through the longest its heartbeat gets old
// here: a beat every 120 seconds (heartbeat.Every, whose package imports this
// one), read every spillEvery and here just before the next one arrives.
// Mutation: a peerMaxAge of 150.
func TestAnAwakeMachineStaysAvailable(t *testing.T) {
	const every, request = 120, 5
	h := newHarness(t, 2, 20, "alpha")
	var first atomic.Int64
	h.gh.variables = func(string) (map[string]string, error) {
		now := h.clock.Now().Unix()
		first.CompareAndSwap(0, now)
		// At the first read the next beat, 3 seconds old, is still on its way.
		start := first.Load() - 3 - every
		beats := (now - request - start) / every
		return map[string]string{"SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 2 arm64", start+beats*every)}, nil
	}
	h.start()
	h.eventually("a heartbeat almost read again", func() bool {
		now, seen := h.clock.Now().Unix(), h.sup.Snapshot().Machines
		if len(seen) == 0 {
			return false
		}
		age := now - seen[0].SeenUnix
		if !seen[0].Available {
			t.Fatalf("not available with a heartbeat %d s old", age)
		}
		return age >= every+int64(spillEvery/time.Second)-5
	})
}

// The status shows the order in force and each machine by its newest heartbeat
// in any repository; one from the future hides nothing. Mutations: the first
// repository's heartbeat; no bound on its time.
func TestSnapshotShowsTheMachines(t *testing.T) {
	h := newHarness(t, 2, 1, "alpha", "beta")
	now := h.clock.Now().Unix()
	set := order.Order{SetMS: now * 1000, Machines: []string{"GAMMA", "EXAMPLEMAC"}}
	h.gh.variables = func(full string) (map[string]string, error) {
		if full == alphaRepo {
			return map[string]string{
				"SHUNTMAN_HB_EXAMPLEMAC": fmt.Sprintf("%d 2 2 arm64", now-200), "SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 2 arm64", now-250),
				"SHUNTMAN_HB_GAMMA": "0 4 0 amd64", order.VarName: "1000000000000 ALPHA",
			}, nil
		}
		return map[string]string{
			"SHUNTMAN_HB_EXAMPLEMAC": fmt.Sprintf("%d 2 1 arm64", now), "SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 2 arm64", now+3600),
			order.VarName: set.Var(),
		}, nil
	}
	h.start()
	want := fmt.Sprintf(`{"order":{"set_ms":%d,"machines":["GAMMA","EXAMPLEMAC"]},"machines":[`+
		`{"machine":"GAMMA","arch":"amd64","available":false,"free":0,"seen_unix":0},`+
		`{"machine":"EXAMPLEMAC","arch":"arm64","available":true,"free":1,"seen_unix":%d},`+
		`{"machine":"ALPHA","arch":"arm64","available":false,"free":0,"seen_unix":%d}]}`, now*1000, now, now-250)
	var got string
	h.eventually("both repositories read", func() bool {
		b, _ := json.Marshal(h.sup.Snapshot().Fleet)
		got = string(b)
		return h.gh.reads(betaRepo) > 0 && h.gh.reads(alphaRepo) > 0 && strings.Count(got, `"machine":`) == 3 && strings.Contains(got, "GAMMA\",\"EX")
	})
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
