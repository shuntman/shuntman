package admit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeProc is one request. The test admits it, ends it with a status, or lets
// it hang.
type fakeProc struct {
	path     string
	args     []string
	admitted chan Grant
	done     chan int
	endOnce  sync.Once

	mu        sync.Mutex
	withdrawn int
	closed    int
}

func (p *fakeProc) Admitted() <-chan Grant { return p.admitted }
func (p *fakeProc) Done() <-chan int       { return p.done }

func (p *fakeProc) Withdraw() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.withdrawn++
}

// Close ends the hold, as the real one does once its stdin closes.
func (p *fakeProc) Close() {
	p.mu.Lock()
	p.closed++
	p.mu.Unlock()
	p.end(0)
}

func (p *fakeProc) admit(g Grant) { p.admitted <- g }

// end makes the child exit with status; before an admission, Admitted closes
// empty.
func (p *fakeProc) end(status int) {
	p.endOnce.Do(func() {
		close(p.admitted)
		p.done <- status
	})
}

func (p *fakeProc) counts() (withdrawn, closed int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.withdrawn, p.closed
}

// fakeRobosled starts fakeProcs. AutoAdmit admits every request at once with
// an empty grant; otherwise each started request is sent on started.
type fakeRobosled struct {
	AutoAdmit bool
	err       error
	started   chan *fakeProc

	mu    sync.Mutex
	procs []*fakeProc
}

func newFakeRobosled() *fakeRobosled { return &fakeRobosled{started: make(chan *fakeProc, 16)} }

func (f *fakeRobosled) start(path string, args []string) (Proc, error) {
	if f.err != nil {
		f.mu.Lock()
		f.procs = append(f.procs, nil)
		f.mu.Unlock()
		return nil, f.err
	}
	p := &fakeProc{path: path, args: args, admitted: make(chan Grant, 1), done: make(chan int, 1)}
	f.mu.Lock()
	f.procs = append(f.procs, p)
	f.mu.Unlock()
	if f.AutoAdmit {
		p.admit(Grant{Hold: "h"})
	} else {
		f.started <- p
	}
	return p, nil
}

func (f *fakeRobosled) starts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.procs)
}

// next is the next request started, within 1s.
func (f *fakeRobosled) next(t *testing.T) *fakeProc {
	t.Helper()
	select {
	case p := <-f.started:
		return p
	case <-time.After(time.Second):
		t.Fatal("no request started within 1s")
		return nil
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

type rig struct {
	gate     *Gate
	robosled *fakeRobosled
	clock    *fakeClock
	path     string
	giveUp   chan time.Time // every Bind's GiveUp timer
	noGrant  chan time.Time // every Bind's noGrantGrace timer

	mu     sync.Mutex
	timers []time.Duration // every timer asked for, in order
}

// newRig builds a gate whose robosled is a file in a temporary directory.
func newRig(t *testing.T) *rig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "robosled")
	if err := os.WriteFile(path, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &rig{robosled: newFakeRobosled(), clock: &fakeClock{t: time.Unix(1_800_000_000, 0)}, path: path, giveUp: make(chan time.Time), noGrant: make(chan time.Time)}
	r.gate = New(Config{
		Robosled: path,
		Label:    "alpha:docker-vm",
		Self:     "/x/pool",
		Size:     func() []string { return []string{"--mem", "6G"} },
		Start:    r.robosled.start,
		Clock:    r.clock.now,
		After: func(d time.Duration) <-chan time.Time {
			r.mu.Lock()
			r.timers = append(r.timers, d)
			r.mu.Unlock()
			switch d {
			case GiveUp:
				return r.giveUp
			case noGrantGrace:
				return r.noGrant
			}
			panic(d)
		},
	})
	return r
}

// asked reports whether exactly the timers want were asked for.
func (r *rig) asked(want ...time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Equal(r.timers, want)
}

// bind runs Bind in the background; its answer arrives on the channel.
func (r *rig) bind(ctx context.Context, runner string) <-chan bool {
	out := make(chan bool, 1)
	go func() { out <- r.gate.Bind(ctx, runner, time.Time{}) }()
	return out
}

func answer(t *testing.T, c <-chan bool) bool {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(time.Second):
		t.Fatal("Bind did not return within 1s")
		return false
	}
}

func stillWaiting(t *testing.T, c <-chan bool) {
	t.Helper()
	select {
	case v := <-c:
		t.Fatalf("Bind returned %v, want it still waiting", v)
	case <-time.After(50 * time.Millisecond):
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 2s: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// A request carries the job's age at GitHub, so it waits in robosled's order
// as if it had queued there then; a runner with no queue time carries none.
// Neither has a timeout. Mutation: the age counted from Bind's own time
// (now - now) gives 0.
func TestBindCarriesTheJobQueueTime(t *testing.T) {
	r := newRig(t)
	r.robosled.AutoAdmit = true
	for _, queued := range []time.Time{r.clock.now().Add(-90 * time.Second), {}} {
		if !r.gate.Bind(context.Background(), "r1", queued) {
			t.Fatal("Bind = false")
		}
	}
	age := []string{"--age", "90000"}
	for i, p := range r.robosled.procs {
		want := slices.Concat([]string{"run", "--restart=no", "--label", "alpha:docker-vm", "--mem", "6G"}, age, []string{"--", "/x/pool", "hold"})
		if p.path != r.path || !slices.Equal(p.args, want) {
			t.Fatalf("request %d: %s %q, want %s %q", i, p.path, p.args, r.path, want)
		}
		age = nil
	}
}

// Mutation: returning true before the admission (right after Start) turns it
// red.
func TestBindWaitsForAdmission(t *testing.T) {
	r := newRig(t)
	got := r.bind(context.Background(), "r1")
	p := r.robosled.next(t)
	stillWaiting(t, got)
	eventually(t, "parked", func() bool {
		h := r.gate.Health()
		return h.State == "parked" && h.Parked == 1
	})
	p.admit(Grant{Hold: "h-1"})
	if !answer(t, got) {
		t.Fatal("Bind = false after the admission")
	}
	if h := r.gate.Health(); h.State != "held" || h.Held != 1 || h.Unbudgeted != 0 {
		t.Fatalf("health once held = %+v", h)
	}
}

// Mutation: returning false on ctx's end without Withdraw (the ticket lingers
// in robosled's queue) turns it red.
func TestBindWithdrawnByContext(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	got := r.bind(ctx, "r1")
	p := r.robosled.next(t)
	cancel()
	if answer(t, got) {
		t.Fatal("Bind = true after its context ended")
	}
	if w, _ := p.counts(); w != 1 {
		t.Fatalf("withdrawn %d times, want 1", w)
	}
}

// Mutation: keeping a late admission (abandon not closing it) turns it red.
func TestLateAdmissionIsClosed(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	got := r.bind(ctx, "r1")
	p := r.robosled.next(t)
	cancel()
	if answer(t, got) {
		t.Fatal("Bind = true after its context ended")
	}
	p.admit(Grant{Hold: "h-late"})
	eventually(t, "the late admission is closed", func() bool { _, c := p.counts(); return c == 1 })
	if h := r.gate.Health(); h.Held != 0 || h.Parked != 0 {
		t.Fatalf("health = %+v, want nothing held or parked", h)
	}
}

// Stop wakes every parked runner and withdraws its request; a later Bind
// starts no request and wakes its runner at once. Mutation: Stop only
// refusing later Binds (not waking the parked ones) turns it red.
func TestStopWakesParkedRunners(t *testing.T) {
	r := newRig(t)
	a := r.bind(context.Background(), "r1")
	pa := r.robosled.next(t)
	b := r.bind(context.Background(), "r2")
	pb := r.robosled.next(t)
	r.gate.Stop()
	if !answer(t, a) || !answer(t, b) || !answer(t, r.bind(context.Background(), "r3")) {
		t.Fatal("a parked Bind returned false after Stop")
	}
	for _, p := range []*fakeProc{pa, pb} {
		if w, _ := p.counts(); w != 1 {
			t.Fatalf("withdrawn %d times, want 1", w)
		}
	}
	if n := r.robosled.starts(); n != 2 {
		t.Fatalf("%d requests, want none after Stop", n)
	}
}

// A latch while a runner is parked withdraws its request and wakes it. Mutation: a latch that only flags the
// gate leaves the Bind waiting.
func TestLatchWakesParkedRunners(t *testing.T) {
	r := newRig(t)
	got := r.bind(context.Background(), "r1")
	p := r.robosled.next(t)
	r.gate.latch(ReasonTooOld, errors.New("robosled is too old"))
	if !answer(t, got) || r.gate.Budgeted() {
		t.Fatal("a parked Bind not woken by the latch")
	}
	if w, _ := p.counts(); w != 1 {
		t.Fatalf("withdrawn %d times, want 1", w)
	}
}

// A request parked for GiveUp is withdrawn and Bind returns false: the runner
// is stopped, never woken.
func TestGiveUpWithdrawsTheRequest(t *testing.T) {
	r := newRig(t)
	got := r.bind(context.Background(), "r1")
	p := r.robosled.next(t)
	stillWaiting(t, got)
	r.giveUp <- time.Time{}
	if answer(t, got) {
		t.Fatal("Bind = true at the give-up")
	}
	if w, _ := p.counts(); w != 1 || !r.gate.Budgeted() {
		t.Fatalf("withdrawn %d times, budgeted %v; want 1, true", w, r.gate.Budgeted())
	}
}

// Mutation: latching on a non-empty Unbudgeted turns it red.
func TestUnbudgetedGrantIsNoLatch(t *testing.T) {
	r := newRig(t)
	for i, text := range []string{"timeout", "x"} {
		got := r.bind(context.Background(), fmt.Sprintf("r%d", i))
		r.robosled.next(t).admit(Grant{Hold: "h", Unbudgeted: text})
		if !answer(t, got) {
			t.Fatalf("Bind = false for a grant unbudgeted %q", text)
		}
		if !r.gate.Budgeted() {
			t.Fatalf("Budgeted() = false after a grant unbudgeted %q", text)
		}
	}
	if h := r.gate.Health(); h.Unbudgeted != 2 || h.LastUnbudgeted != "x" || h.State != "held" {
		t.Fatalf("health = %+v, want 2 unbudgeted, the last x, held", h)
	}
	got := r.bind(context.Background(), "r3")
	r.robosled.next(t).admit(Grant{Hold: "h"})
	if !answer(t, got) {
		t.Fatal("the next Bind = false")
	}
	if n := r.robosled.starts(); n != 3 {
		t.Fatalf("%d requests, want 3", n)
	}
}

// A request that ends before its admission, 70 (robosled failed) or 75 (the
// owner cancelled its ticket), wakes its runner without the budget.
// Mutation: returning false for it (which leaves the job parked) turns it red.
func TestFailedRequestRunsUnbudgeted(t *testing.T) {
	r := newRig(t)
	got := r.bind(context.Background(), "r0")
	r.robosled.next(t).end(75)
	if !answer(t, got) {
		t.Fatal("Bind = false after the request exited 75")
	}
	r.gate.Unbind("r0")
	got = r.bind(context.Background(), "r1")
	r.robosled.next(t).end(70)
	if !answer(t, got) {
		t.Fatal("Bind = false after the request exited 70")
	}
	if !r.gate.Budgeted() {
		t.Fatal("exit 70 latched the gate")
	}
	if h := r.gate.Health(); h.Unbudgeted != 1 || h.LastUnbudgeted != "exit 70" {
		t.Fatalf("health = %+v, want 1 unbudgeted, reason exit 70", h)
	}
	r.gate.Unbind("r1")
	if h := r.gate.Health(); h.Held != 0 || h.Unbudgeted != 0 {
		t.Fatalf("health after Unbind = %+v", h)
	}
}

// onWrite is a log writer that calls itself on each line.
type onWrite func()

func (f onWrite) Write(b []byte) (int, error) { f(); return len(b), nil }

// A runner that ends while its request is being given up leaves nothing in
// the health, whichever way the request failed: its Unbind has run already
// and none comes later. Here it ends at the log line, just before the record.
// Mutation: recording it without a look at its context.
func TestARunnerThatEndedIsNotRecorded(t *testing.T) {
	for name, fail := range map[string]func(*rig, *fakeProc){
		"exit 75":        func(_ *rig, p *fakeProc) { p.end(75) },
		"the grace":      func(r *rig, p *fakeProc) { close(p.admitted); r.noGrant <- time.Time{} },
		"a failed start": nil,
	} {
		r := newRig(t)
		ctx, cancel := context.WithCancel(context.Background())
		logged := false // read only after Bind
		r.gate.log = slog.New(slog.NewTextHandler(onWrite(func() {
			logged = true
			cancel()
			r.gate.Unbind("r1")
		}), nil))
		if fail == nil {
			r.robosled.err = syscall.EAGAIN
		}
		got := r.bind(ctx, "r1")
		if fail != nil {
			fail(r, r.robosled.next(t))
		}
		answer(t, got)
		if h := r.gate.Health(); !logged || h != (Health{State: "idle"}) {
			t.Errorf("%s: logged %v, health %+v; want the line, and nothing held", name, logged, h)
		}
	}
}

// Mutation: treating 64 like any other exit (no latch, a child per Bind)
// turns it red.
func TestUsageExitLatchesUnbudgeted(t *testing.T) {
	r := newRig(t)
	var logs bytes.Buffer // read only after Bind
	r.gate.log = slog.New(slog.NewTextHandler(&logs, nil))
	got := r.bind(context.Background(), "r1")
	r.robosled.next(t).end(64)
	if !answer(t, got) {
		t.Fatal("Bind = false after exit 64")
	}
	if !strings.Contains(logs.String(), "robosled exited 64: it refused the pool's request") {
		t.Fatalf("logged %q, want the refusal and no guess at its cause", logs.String())
	}
	if r.gate.Budgeted() {
		t.Fatal("Budgeted() = true after exit 64")
	}
	if h := r.gate.Health(); h.State != "unbudgeted" || h.Reason != ReasonTooOld {
		t.Fatalf("health = %+v, want unbudgeted, %s", h, ReasonTooOld)
	}
	if !answer(t, r.bind(context.Background(), "r2")) {
		t.Fatal("a latched Bind = false")
	}
	if n := r.robosled.starts(); n != 1 {
		t.Fatalf("%d requests, want 1: a latched Bind starts no child", n)
	}
}

// A child that closes stdout without a grant and stays alive holds nobody:
// the runner's end, Stop and GiveUp still end Bind, and past noGrantGrace the
// runner is woken without the budget, which the log says. The child is
// withdrawn. Mutation: waiting for the child's exit alone turns it red.
func TestAChildThatNeverGrantsNorExitsIsWithdrawn(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(*rig, context.CancelFunc)
		want bool
	}{
		{"the runner ended", func(_ *rig, cancel context.CancelFunc) { cancel() }, false},
		{"Stop", func(r *rig, _ context.CancelFunc) { r.gate.Stop() }, true},
		{"GiveUp", func(r *rig, _ context.CancelFunc) { r.giveUp <- time.Time{} }, false},
		{"the grace", func(r *rig, _ context.CancelFunc) { r.noGrant <- time.Time{} }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			var logs bytes.Buffer // read only after Bind
			r.gate.log = slog.New(slog.NewTextHandler(&logs, nil))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got := r.bind(ctx, "r1")
			p := r.robosled.next(t)
			// A request that waits has its 6 hours alone; the 30 seconds start
			// once no grant can come, and the 6 hours do not start again.
			stillWaiting(t, got)
			if !r.asked(6 * time.Hour) {
				t.Fatal("a request that waits has another timer than its 6 hours")
			}
			close(p.admitted)
			stillWaiting(t, got)
			if !r.asked(6*time.Hour, 30*time.Second) {
				t.Fatal("once no grant can come, want 30 seconds more and the same 6 hours")
			}
			go c.end(r, cancel)
			if v := answer(t, got); v != c.want {
				t.Fatalf("Bind = %v, want %v", v, c.want)
			}
			if w, _ := p.counts(); w != 1 {
				t.Fatalf("withdrawn %d times, want 1", w)
			}
			if c.name == "the grace" && (r.gate.Health().LastUnbudgeted != "no grant" || !strings.Contains(logs.String(), "reason=\"no grant\"")) {
				t.Fatalf("health %+v, logged %q; want the reason in both", r.gate.Health(), logs.String())
			}
			p.done <- 130
		})
	}
}

// Mutation: returning false on a start error turns it red.
func TestStartFailureIsUnbudgeted(t *testing.T) {
	for _, c := range []struct {
		err    error
		reason string
	}{
		{&fs.PathError{Op: "fork/exec", Path: "/x/robosled", Err: fs.ErrNotExist}, ReasonNotInstalled},
		{&fs.PathError{Op: "fork/exec", Path: "/x/robosled", Err: fs.ErrPermission}, ReasonStart},
		{&fs.PathError{Op: "fork/exec", Path: "/x/robosled", Err: syscall.ENOEXEC}, ReasonStart},
		{errors.New("bad CPU type in executable"), ReasonStart}, // any error not known to pass
	} {
		r := newRig(t)
		r.robosled.err = c.err
		if !answer(t, r.bind(context.Background(), "r1")) {
			t.Fatalf("Bind = false after the start error %v", c.err)
		}
		if r.gate.Budgeted() {
			t.Fatalf("Budgeted() = true after the start error %v", c.err)
		}
		if h := r.gate.Health(); h.State != "unbudgeted" || h.Reason != c.reason {
			t.Fatalf("health = %+v, want unbudgeted, %s", h, c.reason)
		}
	}
}

// A start that fails for want of descriptors, processes or memory costs that
// runner its budget, not the class: the next one asks robosled again.
// Mutation: latching on every start error.
func TestTransientStartFailureCostsOneRunner(t *testing.T) {
	for _, cause := range []error{syscall.EMFILE, syscall.ENFILE, syscall.EAGAIN, syscall.ENOMEM} {
		r := newRig(t)
		var logs bytes.Buffer // read only after Bind
		r.gate.log = slog.New(slog.NewTextHandler(&logs, nil))
		r.robosled.err = &fs.PathError{Op: "fork/exec", Path: "/x/robosled", Err: cause}
		if !answer(t, r.bind(context.Background(), "r1")) || !strings.Contains(logs.String(), cause.Error()) {
			t.Fatalf("%v: Bind = false, or no cause in %q", cause, logs.String())
		}
		if h := r.gate.Health(); h.State != "held" || h.Unbudgeted != 1 || h.LastUnbudgeted != ReasonStart {
			t.Fatalf("%v: health = %+v, want r1 alone without the budget", cause, h)
		}
		r.robosled.err = nil
		got := r.bind(context.Background(), "r2")
		r.robosled.next(t).admit(Grant{Hold: "h"})
		if !answer(t, got) || r.gate.Health().Unbudgeted != 1 {
			t.Fatalf("%v: health = %+v, want r2 within the budget", cause, r.gate.Health())
		}
	}
}

func TestLatchClearsOnNewBinary(t *testing.T) {
	r := newRig(t)
	got := r.bind(context.Background(), "r1")
	r.robosled.next(t).end(64)
	answer(t, got)
	if r.gate.Budgeted() {
		t.Fatal("Budgeted() = true with the same binary")
	}
	if err := os.WriteFile(r.path, []byte("v2, a newer robosled"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The health sees the change itself, before any runner asks.
	if h := r.gate.Health(); h.State != "idle" || h.Reason != "" {
		t.Fatalf("health = %+v after the binary changed, want idle", h)
	}
	if !r.gate.Budgeted() {
		t.Fatal("Budgeted() = false after the binary changed")
	}
	got = r.bind(context.Background(), "r2")
	r.robosled.next(t).admit(Grant{Hold: "h"})
	if !answer(t, got) || r.robosled.starts() != 2 {
		t.Fatalf("after the change: %d requests, want 2", r.robosled.starts())
	}

	// With no robosled found, the latch never clears.
	none := New(Config{Label: "alpha:docker-vm", Self: "/x/pool", Start: r.robosled.start})
	if none.Budgeted() || none.Health().Reason != ReasonNotInstalled {
		t.Fatalf("no robosled: budgeted %v, health %+v", none.Budgeted(), none.Health())
	}
	if !none.Bind(context.Background(), "r3", time.Time{}) || r.robosled.starts() != 2 {
		t.Fatalf("no robosled: Bind started a request (%d)", r.robosled.starts())
	}
}

func TestUnbindClosesHold(t *testing.T) {
	r := newRig(t)
	got := r.bind(context.Background(), "r1")
	p := r.robosled.next(t)
	waiting := r.bind(context.Background(), "r2")
	q := r.robosled.next(t)
	p.admit(Grant{Hold: "h-1"})
	answer(t, got)
	r.gate.Unbind("r2") // still waiting: no-op
	r.gate.Unbind("nope")
	if _, c := q.counts(); c != 0 {
		t.Fatal("Unbind closed a waiting request")
	}
	r.gate.Unbind("r1")
	r.gate.Unbind("r1")
	if _, c := p.counts(); c != 1 {
		t.Fatalf("closed %d times, want 1", c)
	}
	q.admit(Grant{Hold: "h-2"})
	answer(t, waiting)
}

func TestHoldLostAfterBind(t *testing.T) {
	r := newRig(t)
	got := r.bind(context.Background(), "r1")
	p := r.robosled.next(t)
	p.admit(Grant{Hold: "h-1"})
	answer(t, got)
	p.end(1)
	eventually(t, "hold-lost", func() bool { return r.gate.Health().Reason == ReasonHoldLost })
	if h := r.gate.Health(); h.Held != 1 || h.State != "held" {
		t.Fatalf("health = %+v, want the runner still held", h)
	}
	r.gate.Unbind("r1")
	if h := r.gate.Health(); h.State != "idle" || h.Reason != "" {
		t.Fatalf("health after Unbind = %+v, want idle", h)
	}
}

// Stop and Close with one parked and two held runners: the parked one's
// request withdrawn and its runner woken, the holds closed.
func TestCloseUnbindsAll(t *testing.T) {
	r := newRig(t)
	var procs []*fakeProc
	for _, name := range []string{"r1", "r2"} {
		got := r.bind(context.Background(), name)
		p := r.robosled.next(t)
		p.admit(Grant{Hold: name})
		answer(t, got)
		procs = append(procs, p)
	}
	waiting := r.bind(context.Background(), "r3")
	w := r.robosled.next(t)
	r.gate.Close()
	if !answer(t, waiting) {
		t.Fatal("a parked Bind = false after Close")
	}
	if n, _ := w.counts(); n != 1 {
		t.Fatalf("the waiter was withdrawn %d times, want 1", n)
	}
	for _, p := range procs {
		if _, c := p.counts(); c != 1 {
			t.Fatalf("a held runner closed %d times, want 1", c)
		}
	}
	if h := r.gate.Health(); h.Held != 0 || h.State != "idle" {
		t.Fatalf("health after Close = %+v", h)
	}
}

func TestHealthPrecedence(t *testing.T) {
	r := newRig(t)
	if h := r.gate.Health(); h.State != "idle" {
		t.Fatalf("health = %+v, want idle", h)
	}
	got := r.bind(context.Background(), "r1")
	r.robosled.next(t).admit(Grant{Hold: "h"})
	answer(t, got)
	if h := r.gate.Health(); h.State != "held" {
		t.Fatalf("health = %+v, want held", h)
	}
	waiting := r.bind(context.Background(), "r2")
	w := r.robosled.next(t)
	// Bind counts the runner parked just after its request started.
	eventually(t, "one parked beside one held", func() bool {
		h := r.gate.Health()
		return h.State == "parked" && h.Held == 1 && h.Parked == 1
	})
	latched := r.bind(context.Background(), "r3")
	r.robosled.next(t).end(64)
	answer(t, latched)
	if h := r.gate.Health(); h.State != "unbudgeted" || h.Reason != ReasonTooOld {
		t.Fatalf("health = %+v, want unbudgeted over parked", h)
	}
	w.admit(Grant{Hold: "h"})
	answer(t, waiting)
}

func TestStartProcReadsTheLine(t *testing.T) {
	var logs bytes.Buffer // read only after a child's Done
	log := slog.New(slog.NewTextHandler(&logs, nil))
	dir := t.TempDir()
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	hold := script("hold", `echo a note >&2; echo '{"hold":"h-1","unbudgeted":""}'; cat >/dev/null; exit 3`)
	p, err := StartProc(log)(hold, []string{"run", "--", "/x/pool", "hold"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case g, ok := <-p.Admitted():
		if !ok || g != (Grant{Hold: "h-1"}) {
			t.Fatalf("grant %+v %v", g, ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no grant within 5s")
	}
	select {
	case s := <-p.Done():
		t.Fatalf("the hold exited %d before Close", s)
	case <-time.After(50 * time.Millisecond):
	}
	p.Close()
	select {
	case s := <-p.Done():
		if s != 3 {
			t.Fatalf("exit %d after Close, want the command's 3", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hold did not end within 5s of Close")
	}
	if logs.Len() != 0 {
		t.Fatalf("an admitted request logged %q", logs.String())
	}

	old := script("old", "echo 'unknown flag: --age' >&2; exit 64")
	p, err = StartProc(log)(old, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case g, ok := <-p.Admitted():
		if ok {
			t.Fatalf("a grant %+v from a child that printed nothing", g)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Admitted not closed within 5s")
	}
	if s := <-p.Done(); s != 64 {
		t.Fatalf("exit %d, want 64", s)
	}
	// robosled's own reason reaches the pool's log. Mutation: dropping stderr.
	if l := logs.String(); !strings.Contains(l, "level=WARN") || !strings.Contains(l, "unknown flag: --age") || !strings.Contains(l, "status=64") {
		t.Fatalf("a refused request logged %q, want robosled's message", l)
	}
}

// A withdrawn request logs nothing; a child that ignores the withdrawal is
// killed after withdrawGrace, and a child of its own that waits on the
// request's stdin ends with it. Mutation: no kill leaves it running, as does
// a stdin left open; logging exit 130 logs a withdrawal.
func TestWithdrawEndsTheChild(t *testing.T) {
	defer func(d time.Duration) { withdrawGrace = d }(withdrawGrace)
	withdrawGrace = 200 * time.Millisecond
	for trap, want := range map[string]int{
		"trap 'exit 130' INT": 130,
		"trap : INT":          -1,
		"trap : INT; exec 3<&0; cat <&3 >/dev/null &": -1, // cat keeps stdin and stderr
	} {
		var logs bytes.Buffer // read only after Done
		path := filepath.Join(t.TempDir(), "robosled")
		script := "#!/bin/sh\n" + trap + "\necho waiting >&2\nexec >/dev/null\nwhile :; do sleep 0.05; done\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		p, err := StartProc(slog.New(slog.NewTextHandler(&logs, nil)))(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-p.Admitted() // closed with stdout, no line read: the trap is set
		p.Withdraw()
		select {
		case s := <-p.Done():
			if s != want || logs.Len() != 0 {
				t.Errorf("%s: exit %d, logged %q; want %d and nothing", trap, s, logs.String(), want)
			}
		case <-time.After(3 * time.Second):
			_ = p.(*proc).cmd.Process.Kill()
			t.Errorf("%s: the child outlived its withdrawal", trap)
		}
	}
}

// fakeStatus writes a robosled that prints body for `status --json`, after
// sleeping when body is "sleep", and records each `cancel <id>`.
func fakeStatus(t *testing.T, body string) (path, cancelled string) {
	t.Helper()
	dir := t.TempDir()
	path, cancelled = filepath.Join(dir, "robosled"), filepath.Join(dir, "cancelled")
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\ncase \"$1 $2\" in\n'status --json') [ \"$(cat %[1]s/status.json)\" = sleep ] && exec sleep 5; cat %[1]s/status.json ;;\n'cancel '*) echo \"$2\" >> %[1]s/cancelled ;;\nesac\n", dir)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, cancelled
}

// AdmitsMiB reads mem.admits_mib; a status without it, a read that times
// out or a bad document is an error.
func TestAdmitsMiB(t *testing.T) {
	defer func(d time.Duration) { statusTimeout = d }(statusTimeout)
	statusTimeout = time.Second
	for body, want := range map[string]string{
		`{"mem":{"admits_mib":5120}}`: "5120 <nil>",
		`{"mem":{"room_mib":9000}}`:   "error",
		`{"mem":null}`:                "error",
		`not json`:                    "error",
		"sleep":                       "error",
	} {
		path, _ := fakeStatus(t, body)
		mib, err := AdmitsMiB(context.Background(), path)
		got := fmt.Sprint(mib, " ", err)
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("%s: %s, want %s", body, got, want)
		}
	}
}

// A new gate cancels, by id, once each, the waiting tickets of its label: a
// previous pool's.
func TestStartCancelsOrphanedRequests(t *testing.T) {
	path, cancelled := fakeStatus(t, `{"tickets":[
		{"id":"1-a","label":"alpha:docker-vm","state":"waiting"},
		{"id":"2-b","label":"alpha:docker-vm","state":"dead"},
		{"id":"3-c","label":"beta:docker-vm","state":"waiting"},
		{"id":"4-d","label":"alpha:docker-vm","state":"waiting"}]}`)
	New(Config{Robosled: path, Label: "alpha:docker-vm"})
	if b, _ := os.ReadFile(cancelled); string(b) != "1-a\n4-d\n" {
		t.Fatalf("cancelled %q, want 1-a and 4-d", b)
	}
}

// trimRig is a gate with TrimTo whose robosled is a script that records each
// trim and then runs body.
func trimRig(t *testing.T, body string) (r *rig, trims func() string, logs func() string) {
	t.Helper()
	r = newRig(t)
	dir := filepath.Dir(r.path)
	script := "#!/bin/sh\n[ \"$1\" = trim ] || exit 0\necho \"$*\" >> " + dir + "/trims\n" + body + "\n"
	if err := os.WriteFile(r.path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var buf bytes.Buffer
	r.gate.cfg.TrimTo = "2G"
	r.gate.log = slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
	return r, func() string { b, _ := os.ReadFile(dir + "/trims"); return string(b) },
		func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// An admitted request's reservation is lowered once, by its hold id. One
// robosled ran outside the budget reserves nothing, and is not. Mutation:
// trimming every grant trims the unbudgeted one.
func TestAdmittedReservationIsLowered(t *testing.T) {
	r, trims, logs := trimRig(t, "")
	for _, g := range []Grant{{Hold: "h-0", Unbudgeted: "degraded"}, {Hold: "h-1"}} {
		got := r.bind(context.Background(), "runner-"+g.Hold)
		r.robosled.next(t).admit(g)
		if !answer(t, got) {
			t.Fatalf("Bind = false for %+v", g)
		}
	}
	eventually(t, "the trim", func() bool { return trims() != "" })
	time.Sleep(50 * time.Millisecond)
	if got := trims(); got != "trim h-1 --to 2G\n" || strings.Contains(logs(), "lowering") {
		t.Fatalf("trims %q, logs %q; want h-1's alone", got, logs())
	}
}

// Trims that keep failing are logged once, not once per job, until one
// succeeds, and change nothing for the runners, which keep their holds. Mutation: closing the hold
// on a failed trim, or a warning for each.
func TestFailedTrimKeepsTheHold(t *testing.T) {
	r, trims, logs := trimRig(t, "[ -e \"$0.ok\" ] || { echo 'trim: no such command' >&2; exit 64; }")
	for i, warnings := range []int{1, 1, 1, 2} { // the third trim succeeds
		runner := fmt.Sprintf("r%d", i+1)
		_ = os.Remove(r.path + ".ok")
		if i == 2 {
			if err := os.WriteFile(r.path+".ok", nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got := r.bind(context.Background(), runner)
		p := r.robosled.next(t)
		p.admit(Grant{Hold: "h-" + runner})
		if !answer(t, got) {
			t.Fatal("Bind = false")
		}
		eventually(t, "the trim", func() bool { return strings.Contains(trims(), "h-"+runner) })
		time.Sleep(100 * time.Millisecond) // its failure would be logged by now
		if _, closed := p.counts(); closed != 0 || strings.Count(logs(), "trim: no such command") != warnings {
			t.Fatalf("%s: closed %d, logs %q; want the hold kept and %d warnings in all", runner, closed, logs(), warnings)
		}
	}
	if h := r.gate.Health(); h.State != "held" || h.Held != 4 || h.Unbudgeted != 0 {
		t.Fatalf("health %+v, want held within the budget", h)
	}
}

// A job that ends while its trim still runs takes the trim with it, and that
// is no failure. Mutation: a trim that outlives Unbind is logged as failed.
func TestUnbindEndsTheTrim(t *testing.T) {
	r, _, logs := trimRig(t, "echo $$ >> \"$0.pid\"; exec sleep 5")
	got := r.bind(context.Background(), "r1")
	r.robosled.next(t).admit(Grant{Hold: "h-1"})
	answer(t, got)
	var pid int
	eventually(t, "the trim runs", func() bool {
		b, _ := os.ReadFile(r.path + ".pid")
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return pid > 0
	})
	r.gate.Unbind("r1")
	eventually(t, "the trim gone", func() bool { return syscall.Kill(pid, 0) != nil })
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(logs(), "lowering") {
		t.Fatalf("logged %q for a job that ended", logs())
	}
}
