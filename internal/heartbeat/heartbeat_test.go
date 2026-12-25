package heartbeat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shuntman/shuntman/internal/ghauth"
	"github.com/shuntman/shuntman/internal/github"
	"github.com/shuntman/shuntman/internal/machine"
	"github.com/shuntman/shuntman/internal/power"
	"github.com/shuntman/shuntman/internal/supervisor"
)

// The routing action accepts exactly the shapes in route/route.sh; the tests
// take the expressions from that file, so a change there reaches this package.
var routeKey, routeValue = routeRegexps()

// routeRegexps extracts the two jq test() expressions of route.sh (written as
// \\A...\\z inside a jq string) and returns them as anchored Go expressions.
func routeRegexps() (key, value *regexp.Regexp) {
	b, err := os.ReadFile(filepath.Join("..", "..", "route", "route.sh"))
	if err != nil {
		panic(err)
	}
	re := regexp.MustCompile(`test\("\\\\A(.+?)\\\\z"\)`)
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		x := regexp.MustCompile("^" + m[1] + "$")
		switch {
		case strings.HasPrefix(m[1], "SHUNTMAN_HB_"):
			key = x
		case strings.HasPrefix(m[1], "[0-9]"):
			value = x
		}
	}
	if key == nil || value == nil {
		panic("route/route.sh: the heartbeat key and value expressions were not found")
	}
	return key, value
}

type write struct{ repo, name, value string }

// fakeVars keeps the withdrawals (epoch 0) apart from the beats.
type fakeVars struct {
	mu        sync.Mutex
	writes    []write
	withdrawn []write
	err       error
}

func (f *fakeVars) SetVariable(ctx context.Context, repo, name, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(value, "0 ") {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f.withdrawn = append(f.withdrawn, write{repo, name, value})
	} else {
		f.writes = append(f.writes, write{repo, name, value})
	}
	return f.err
}

// taken is the repositories whose heartbeat was withdrawn, in order.
func (f *fakeVars) taken() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var repos []string
	for _, w := range f.withdrawn {
		repos = append(repos, w.repo+" "+w.value)
	}
	slices.Sort(repos)
	return strings.Join(repos, ", ")
}

func (f *fakeVars) all() []write {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]write(nil), f.writes...)
}

// fakeSnap serves a fixed Snapshot and counts how often it was asked, so a
// test that expects silence can wait for several ticks to have passed.
type fakeSnap struct {
	mu    sync.Mutex
	snap  supervisor.Snapshot
	calls int
}

func (f *fakeSnap) get() supervisor.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.snap
}

func (f *fakeSnap) set(s supervisor.Snapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap = s
}

func (f *fakeSnap) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func snapshot(slots int, projects ...supervisor.ProjectHealth) supervisor.Snapshot {
	return supervisor.Snapshot{Machine: "examplemac", Arch: "amd64", Slots: slots, Docker: true, Projects: projects}
}

func project(repo string, healthy bool) supervisor.ProjectHealth {
	return supervisor.ProjectHealth{Repo: repo, Healthy: healthy}
}

var fixedNow = func() time.Time { return time.Unix(1_800_000_000, 0) }

func start(t *testing.T, cfg Config) (stop func()) {
	t.Helper()
	if cfg.Every == 0 {
		cfg.Every = 5 * time.Millisecond
	}
	if cfg.Now == nil {
		cfg.Now = fixedNow
	}
	cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, cfg)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("Run did not return after its context ended")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHeartbeatWritesOnlyHealthy(t *testing.T) {
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true), project("example/beta", false))}
	vars := &fakeVars{}
	stop := start(t, Config{Snapshot: snap.get, Vars: vars})
	waitFor(t, "a heartbeat", func() bool { return len(vars.all()) > 0 })
	stop()

	for _, w := range vars.all() {
		if w.repo != "example/alpha" {
			t.Errorf("wrote %q for %s, which is not healthy", w.name, w.repo)
		}
		if w.name != "SHUNTMAN_HB_EXAMPLEMAC" {
			t.Errorf("name = %q, want SHUNTMAN_HB_EXAMPLEMAC", w.name)
		}
		if w.value != "1800000000 2 0 amd64" {
			t.Errorf("value = %q, want the clock's epoch, the slots, the free slots and the architecture", w.value)
		}
	}
	if got := len(vars.all()); got < 1 {
		t.Fatalf("%d writes", got)
	}
}

func TestHeartbeatWritesOncePerHealthyProjectPerTick(t *testing.T) {
	snap := &fakeSnap{snap: snapshot(4, project("example/alpha", true), project("example/beta", true))}
	vars := &fakeVars{}
	stop := start(t, Config{Every: time.Hour, Snapshot: snap.get, Vars: vars})
	waitFor(t, "the first beat", func() bool { return len(vars.all()) >= 2 })
	stop()
	got := vars.all()
	if len(got) != 2 || got[0].repo != "example/alpha" || got[1].repo != "example/beta" {
		t.Fatalf("writes = %+v, want one per project at the first beat", got)
	}
}

// A healthy docker class advertises nothing: the routing action sends only the
// <identity>-local jobs here, and its container class is down.
func TestHeartbeatSkipsTheDockerClass(t *testing.T) {
	docker := project("example/alpha", true)
	docker.DockerClass = true
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", false), docker, project("example/beta", true))}
	vars := &fakeVars{}
	stop := start(t, Config{Every: time.Hour, Snapshot: snap.get, Vars: vars})
	waitFor(t, "the first beat", func() bool { return len(vars.all()) >= 1 })
	stop()
	if got := vars.all(); len(got) != 1 || got[0].repo != "example/beta" {
		t.Fatalf("writes = %+v, want example/beta's alone", got)
	}
}

func TestHeartbeatSilentWhenDockerDownOrProbe(t *testing.T) {
	for name, mutate := range map[string]func(*supervisor.Snapshot){
		"docker down": func(s *supervisor.Snapshot) { s.Docker = false },
		"probe mode":  func(s *supervisor.Snapshot) { s.Probe = true },
		"no machine":  func(s *supervisor.Snapshot) { s.Machine = "" },
		"no slots":    func(s *supervisor.Snapshot) { s.Slots = 0 },
		"no arch":     func(s *supervisor.Snapshot) { s.Arch = "" },
	} {
		t.Run(name, func(t *testing.T) {
			s := snapshot(2, project("example/alpha", true))
			mutate(&s)
			snap := &fakeSnap{snap: s}
			vars := &fakeVars{}
			stop := start(t, Config{Snapshot: snap.get, Vars: vars})
			waitFor(t, "several ticks", func() bool { return snap.count() >= 4 })
			stop()
			if w := vars.all(); len(w) != 0 {
				t.Fatalf("wrote %+v, want silence", w)
			}
		})
	}
}

func TestHeartbeatStopsWithContext(t *testing.T) {
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true))}
	vars := &fakeVars{}
	stop := start(t, Config{Snapshot: snap.get, Vars: vars})
	waitFor(t, "a heartbeat", func() bool { return len(vars.all()) > 0 })
	stop() // fails the test if Run does not return
	before := len(vars.all())
	time.Sleep(30 * time.Millisecond)
	if after := len(vars.all()); after != before {
		t.Fatalf("%d writes after Run returned", after-before)
	}
}

// Every value the heartbeat writes must be one the routing action accepts, for
// any Snapshot the pool can produce: the slot count is clamped to 1..8.
func TestHeartbeatWritesOnlyWhatRoutingAccepts(t *testing.T) {
	for _, tc := range []struct {
		slots int
		want  string // "" means no write
	}{
		{-1, ""}, {0, ""}, {1, "1"}, {4, "4"}, {8, "8"}, {9, "8"}, {1000, "8"},
	} {
		t.Run(fmt.Sprint(tc.slots), func(t *testing.T) {
			snap := &fakeSnap{snap: snapshot(tc.slots, project("example/alpha", true))}
			vars := &fakeVars{}
			stop := start(t, Config{Snapshot: snap.get, Vars: vars})
			if tc.want == "" {
				waitFor(t, "several ticks", func() bool { return snap.count() >= 4 })
			} else {
				waitFor(t, "a heartbeat", func() bool { return len(vars.all()) > 0 })
			}
			stop()
			ws := vars.all()
			if tc.want == "" {
				if len(ws) != 0 {
					t.Fatalf("wrote %+v for %d slots", ws, tc.slots)
				}
				return
			}
			for _, w := range ws {
				if !routeKey.MatchString(w.name) || !routeValue.MatchString(w.value) {
					t.Errorf("(%q, %q) is rejected by the routing action", w.name, w.value)
				}
				if w.value != "1800000000 "+tc.want+" 0 amd64" {
					t.Errorf("value = %q, want slots %s", w.value, tc.want)
				}
			}
		})
	}
}

func TestVarNameValidatesLikeRouting(t *testing.T) {
	for _, tc := range []struct {
		machine string
		want    string
		ok      bool
	}{
		{"examplemac", "SHUNTMAN_HB_EXAMPLEMAC", true},
		{"mac2", "SHUNTMAN_HB_MAC2", true},
		{"examplemacb", "SHUNTMAN_HB_EXAMPLEMACB", true},
		{"123456789012", "SHUNTMAN_HB_123456789012", true},
		{"", "", false},
		{"1234567890123", "", false},
		{"example-mac", "", false},
		{"example mac", "", false},
		{"mac\n", "", false},
	} {
		got, err := machine.VarName(tc.machine)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("machine.VarName(%q) = %q, %v; want %q ok=%v", tc.machine, got, err, tc.want, tc.ok)
		}
		if err == nil && !routeKey.MatchString(got) {
			t.Errorf("machine.VarName(%q) = %q, which routing rejects", tc.machine, got)
		}
	}
}

// Every value machine.Value writes, at its bounds too, is one the routing
// action accepts.
func TestValueMatchesRouting(t *testing.T) {
	for _, tc := range []struct {
		epoch       int64
		slots, free int
		arch        string
	}{
		{999_999_999_999, 8, 8, "arm64"}, {0, 1, 0, "amd64"}, {100, 9, 9, "amd64"}, {100, 2, -1, "arm64"},
	} {
		if v, ok := machine.Value(tc.epoch, tc.slots, tc.free, tc.arch); !ok || !routeValue.MatchString(v) {
			t.Errorf("machine.Value(%d, %d, %d, %q) = %q, %v; the routing action rejects it", tc.epoch, tc.slots, tc.free, tc.arch, v, ok)
		}
	}
}

// Every healthy container project gets the four-field value, whether or not
// its marker orders the machines.
func TestHeartbeatWritesTheFreeSlotsAndTheArchitectureEverywhere(t *testing.T) {
	s := snapshot(2, project("example/alpha", true), project("example/beta", true))
	s.Free = 1
	vars := &fakeVars{}
	stop := start(t, Config{Every: time.Hour, Snapshot: (&fakeSnap{snap: s}).get, Vars: vars})
	waitFor(t, "the first beat", func() bool { return len(vars.all()) >= 2 })
	stop()
	for _, w := range vars.all() {
		if w.value != "1800000000 2 1 amd64" {
			t.Fatalf("writes = %+v, want the four-field value in each repository", vars.all())
		}
	}
}

// fakeClock is a clock the test moves: an After fires once the clock reaches
// its time.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []fakeTimer
}

type fakeTimer struct {
	at time.Time
	ch chan time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, fakeTimer{c.now.Add(d), ch})
	c.fireLocked()
	return ch
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.fireLocked()
}

func (c *fakeClock) fireLocked() {
	left := c.timers[:0]
	for _, t := range c.timers {
		if t.at.After(c.now) {
			left = append(left, t)
		} else {
			t.ch <- c.now
		}
	}
	c.timers = left
}

func (c *fakeClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// A wake 5 s after a beat brings the next one forward to 15 s; without a wake
// the next comes 120 s after the last, a woken one included.
func TestHeartbeatOnFreeChange(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_800_000_000, 0)}
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true))}
	vars := &fakeVars{}
	wake := make(chan struct{}, 1)
	start(t, Config{Every: Every, Snapshot: snap.get, Vars: vars, Wake: wake, Now: clock.Now, After: clock.After})
	waitFor(t, "the first beat", func() bool { return len(vars.all()) == 1 && clock.pending() == 2 })
	clock.advance(5 * time.Second)
	wake <- struct{}{}
	waitFor(t, "the wake to be heard", func() bool { return clock.pending() == 3 })
	clock.advance(9 * time.Second)
	if n := len(vars.all()); n != 1 {
		t.Fatalf("%d writes 14 s after the first beat, want 1", n)
	}
	clock.advance(time.Second)
	waitFor(t, "a beat 15 s after the first", func() bool { return len(vars.all()) == 2 && clock.pending() == 3 })
	if w := vars.all()[1]; w.value != "1800000015 2 0 amd64" {
		t.Fatalf("value = %q, want the beat at 15 s", w.value)
	}
	clock.advance(119 * time.Second)
	time.Sleep(20 * time.Millisecond) // a beat at 120 s would show by now
	if n := len(vars.all()); n != 2 {
		t.Fatalf("%d writes 119 s after the woken beat, want 2", n)
	}
	clock.advance(time.Second)
	waitFor(t, "the periodic beat 120 s after the woken one", func() bool { return len(vars.all()) == 3 })
}

func TestHeartbeatKeepsGoingAfterATransientError(t *testing.T) {
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true))}
	vars := &fakeVars{err: errors.New("github: server error")}
	fatalCalls := 0
	var mu sync.Mutex
	stop := start(t, Config{Snapshot: snap.get, Vars: vars, Fatal: func(error) bool {
		mu.Lock()
		defer mu.Unlock()
		fatalCalls++
		return false
	}})
	// Not the writes: a stop between a write and its Fatal rightly skips Fatal.
	waitFor(t, "Fatal asked about three failures", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return fatalCalls >= 3
	})
	stop()
}

// A rejected or unreadable login ends the heartbeat and is handed to Fatal,
// which ends the process the way the supervisor's own GitHub calls do.
func TestHeartbeatLoginLossIsHandedToFatalAndStopsTheLoop(t *testing.T) {
	for name, cause := range map[string]error{
		"rejected token": fmt.Errorf("setting a variable: %w", github.ErrUnauthorized),
		"no token":       fmt.Errorf("%w: gh auth token exited with status 1", ghauth.ErrNoToken),
	} {
		t.Run(name, func(t *testing.T) {
			snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true))}
			vars := &fakeVars{err: cause}
			var mu sync.Mutex
			var got []error
			cfg := Config{
				Every:    5 * time.Millisecond,
				Snapshot: snap.get,
				Vars:     vars,
				Now:      fixedNow,
				Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
				Fatal: func(err error) bool {
					mu.Lock()
					defer mu.Unlock()
					got = append(got, err)
					return true
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); Run(ctx, cfg) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Run kept going after Fatal took the error")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || !errors.Is(got[0], cause) {
				t.Fatalf("Fatal saw %v, want exactly the login error", got)
			}
			if n := len(vars.all()); n != 1 {
				t.Fatalf("%d writes, want the loop to stop at the first failure", n)
			}
		})
	}
}

func TestHeartbeatFailureDuringShutdownIsNotFatal(t *testing.T) {
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	vars := &cancelingVars{cancel: cancel}
	called := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Config{
			Every: time.Hour, Snapshot: snap.get, Vars: vars, Now: fixedNow,
			Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
			Fatal: func(error) bool { called = true; return true },
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	if !vars.wrote() {
		t.Fatal("the heartbeat never wrote, so the shutdown case was not exercised")
	}
	if called {
		t.Fatal("an error caused by the shutdown itself was reported as a lost login")
	}
}

type cancelingVars struct {
	cancel context.CancelFunc
	n      atomic.Int32
}

func (c *cancelingVars) wrote() bool { return c.n.Load() > 0 }

func (c *cancelingVars) SetVariable(ctx context.Context, _, _, _ string) error {
	c.n.Add(1)
	c.cancel()
	return fmt.Errorf("%w: %w", ctx.Err(), github.ErrUnauthorized)
}

func TestHeartbeatLogsAFailureWithoutTheValue(t *testing.T) {
	var buf strings.Builder
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true))}
	vars := &fakeVars{err: errors.New("boom")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Config{
			Every: time.Hour, Snapshot: snap.get, Vars: vars, Now: fixedNow,
			Log: slog.New(slog.NewTextHandler(&buf, nil)),
		})
	}()
	waitFor(t, "a failed write", func() bool { return len(vars.all()) > 0 })
	cancel()
	<-done
	if !strings.Contains(buf.String(), "example/alpha") || !strings.Contains(buf.String(), "boom") {
		t.Fatalf("log = %q, want the repository and the error", buf.String())
	}
}

// Asleep: the capacity goes to 0 and the heartbeats are withdrawn before the
// machine is let go, and nothing is written, whatever wakes or time pass, until
// it is awake again; then it beats at once. Mutations: answer first; keep the
// timers while asleep; leave the beat after a wake to its period.
func TestHeartbeatAsleep(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_800_000_000, 0)}
	snap := &fakeSnap{snap: snapshot(2, project("example/alpha", true), project("example/beta", false))}
	vars := &fakeVars{}
	wake, events := make(chan struct{}), make(chan power.Event, 1)
	var awake atomic.Bool
	awake.Store(true)
	start(t, Config{Every: Every, Snapshot: snap.get, Vars: vars, Wake: wake, Now: clock.Now, After: clock.After, Power: events, SetAwake: awake.Store})
	waitFor(t, "the first beat", func() bool { return len(vars.all()) == 1 })
	atAnswer := make(chan string, 1)
	events <- power.Event{Answer: func() { atAnswer <- fmt.Sprint(awake.Load(), " ", vars.taken()) }}
	if got := <-atAnswer; got != "false example/alpha 0 2 0 amd64" {
		t.Fatalf("when the machine was let go: %q", got)
	}
	for range 3 { // a maintenance wake: time passes and slots change
		clock.advance(Every)
		wake <- struct{}{}
	}
	if n := len(vars.all()); n != 1 {
		t.Fatalf("%d beats, want none while asleep", n-1)
	}
	events <- power.Event{Awake: true, Answer: func() {}}
	waitFor(t, "a beat at the wake", func() bool { return len(vars.all()) == 2 && awake.Load() })
}

// A project that turns unhealthy, or Docker going down, withdraws within
// checkEvery what was written, once; healthy again, it beats before its period.
// Mutations: withdraw everything; wait for the period.
func TestHeartbeatWithdrawsWhatCannotRun(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_800_000_000, 0)}
	both := snapshot(2, project("example/alpha", true), project("example/beta", true))
	snap, vars := &fakeSnap{snap: both}, &fakeVars{}
	start(t, Config{Every: Every, Snapshot: snap.get, Vars: vars, Now: clock.Now, After: clock.After})
	waitFor(t, "the first beat", func() bool { return len(vars.all()) == 2 && clock.pending() == 2 })
	snap.set(snapshot(2, project("example/alpha", true), project("example/beta", false)))
	clock.advance(checkEvery)
	waitFor(t, "beta withdrawn", func() bool { return vars.taken() == "example/beta 0 2 0 amd64" && clock.pending() == 2 })
	down := both
	down.Docker = false
	snap.set(down)
	clock.advance(checkEvery)
	waitFor(t, "alpha withdrawn", func() bool {
		return vars.taken() == "example/alpha 0 2 0 amd64, example/beta 0 2 0 amd64" && clock.pending() == 2
	})
	snap.set(both)
	clock.advance(checkEvery)
	waitFor(t, "both back", func() bool { return len(vars.all()) == 4 })
}

// A stopping pool withdraws; afterwards a sleep is still answered at once, as
// the drain may take long. Mutation: Run returns without either.
func TestHeartbeatStopWithdraws(t *testing.T) {
	vars, events := &fakeVars{}, make(chan power.Event, 1)
	stop := start(t, Config{Every: time.Hour, Snapshot: (&fakeSnap{snap: snapshot(2, project("example/alpha", true))}).get, Vars: vars, Power: events, SetAwake: func(bool) {}})
	waitFor(t, "a heartbeat", func() bool { return len(vars.all()) == 1 })
	stop()
	if got := vars.taken(); got != "example/alpha 0 2 0 amd64" {
		t.Fatalf("withdrawn at the stop: %q", got)
	}
	answered := make(chan struct{})
	events <- power.Event{Answer: func() { close(answered) }}
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("a sleep during the drain was not answered")
	}
}

// A failed beat is tried again after wakeGap, once: right after a wake the
// network may not be up yet. Mutations: no second try; one after every failure.
func TestHeartbeatTriesAFailedBeatAgainOnce(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_800_000_000, 0)}
	vars := &fakeVars{err: errors.New("no route to host")}
	start(t, Config{Every: Every, Snapshot: (&fakeSnap{snap: snapshot(2, project("example/alpha", true))}).get, Vars: vars, Now: clock.Now, After: clock.After})
	waitFor(t, "the first beat", func() bool { return len(vars.all()) == 1 && clock.pending() == 3 })
	clock.advance(wakeGap)
	waitFor(t, "the second try", func() bool { return len(vars.all()) == 2 && clock.pending() == 3 })
	clock.advance(wakeGap)
	time.Sleep(20 * time.Millisecond) // a third try would show by now
	if n := len(vars.all()); n != 2 {
		t.Fatalf("%d tries, want the next at its period", n)
	}
}
