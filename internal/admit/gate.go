// Package admit asks robosled, the Mac's memory admission, for room for a
// runner that took its job and is parked before the job's first step. Each
// parked runner gets one request: `robosled run` with the class's size, whose
// command, `shuntman hold`, reports the admission on one stdout line and then waits
// on its stdin, so the room stays held until the pool closes that pipe.
//
// A request can only fail towards waking the runner without the budget, never
// towards a job left parked: a grant robosled gives outside the budget, a
// request that ends before it is admitted and a passing failure to start one
// each wake that one runner unbudgeted. A robosled that is missing, fails to
// start for any other cause or refuses the request's command line latches the
// gate off until the binary changes.
package admit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/shuntman/shuntman/internal/runner"
)

// GiveUp is how long a request may wait: GitHub's timeout-minutes counts the
// parked time but does not end the park, so past it the request is withdrawn
// and the runner stopped (Bind returns false), never woken.
const GiveUp = 360 * time.Minute

// noGrantGrace is how long a request that can no longer be granted has to end
// by itself; past it the runner is woken without the budget.
const noGrantGrace = 30 * time.Second

// exitUsage is robosled's exit status for a command line it does not accept: a
// flag it does not know, or a size or a label it refuses.
const exitUsage = 64

// Latch reasons.
const (
	ReasonNotInstalled = "not-installed"
	ReasonStart        = "start"
	ReasonTooOld       = "robosled-too-old"
	// ReasonHoldLost is Health's reason while a held runner's hold has ended
	// before its Unbind.
	ReasonHoldLost = "hold-lost"
)

// Grant is the line a request's hold printed when robosled ran it.
type Grant struct {
	// Hold is robosled's id for the hold (ROBOSLED_HOLD).
	Hold string
	// Unbudgeted is non-empty when robosled ran the hold outside the budget
	// (ROBOSLED_UNBUDGETED); its text is shown, never interpreted.
	Unbudgeted string
}

// Proc is one running request.
type Proc interface {
	// Admitted yields one value on admission; it is closed empty when no
	// grant can come: the child ended first, or its stdout did.
	Admitted() <-chan Grant
	// Done yields the child's exit status (-1 when killed by a signal).
	Done() <-chan int
	// Withdraw asks a waiting request to give up (SIGINT; robosled withdraws
	// and exits 130).
	Withdraw()
	// Close closes the hold's stdin; the hold ends.
	Close()
}

// Config configures one Gate.
type Config struct {
	// Robosled is the path of the installed robosled; "" means none was
	// found, and the gate stays latched.
	Robosled string
	// Label is the request's label, <identity>:<class>.
	Label string
	// Self is the pool executable, run as `<Self> hold`.
	Self string
	// Size returns the size flags, read per request, such as ["--mem", "4G"].
	Size func() []string
	// TrimTo, such as 2G and at most the size asked, is what an admitted
	// request goes on reserving a minute after its admission (trim); "" keeps
	// the size asked until the hold ends.
	TrimTo string
	// Start starts a request's process; StartProc is the real one.
	Start func(path string, args []string) (Proc, error)
	// Clock is the gate's time, nil time.Now; After its timer, nil time.After.
	Clock func() time.Time
	After func(time.Duration) <-chan time.Time
	Log   *slog.Logger
}

// Health is the gate's state for /healthz, with its field names.
type Health struct {
	// State is "unbudgeted" (latched), "parked", "held" or "idle", in that
	// precedence.
	State string `json:"state"`
	// Reason is the latch's reason while latched, else "hold-lost" while a
	// held runner's hold has ended, else "".
	Reason string `json:"reason,omitempty"`
	// Parked is the number of runners whose request waits for robosled.
	Parked int `json:"parked"`
	// Held is the number of bound runners.
	Held int `json:"held"`
	// Unbudgeted is the number of bound runners running without the budget.
	Unbudgeted int `json:"unbudgeted"`
	// LastUnbudgeted is the reason of the last runner bound without the
	// budget.
	LastUnbudgeted string `json:"last_unbudgeted,omitempty"`
}

// held is one bound runner. proc is nil when the request ended before it was
// admitted; unbudgeted is the reason it runs without the budget, if it does.
type held struct {
	proc       Proc
	unbudgeted string
	lost       bool
	ended      context.CancelFunc // ends the hold's trim; set with proc
}

// Gate makes one robosled request per runner.
type Gate struct {
	cfg   Config
	clock func() time.Time
	after func(time.Duration) <-chan time.Time
	log   *slog.Logger
	// wake (under mu) is closed by Stop and while latched: Binds wake on it.
	wake chan struct{}

	mu       sync.Mutex
	stopped  bool
	latched  bool
	reason   string
	binary   os.FileInfo // the binary's stat when the latch was set; nil if it had none
	parked   int
	held     map[string]*held
	lastUnbg string
	trims    runner.FailureLog // of every runner's trim
}

// New returns a gate. With no robosled found it starts latched. With one, it
// first cancels, by id, every ticket of its label that still waits: those of
// a previous pool, whose runners are gone or parked unseen.
func New(cfg Config) *Gate {
	g := &Gate{
		cfg:   cfg,
		clock: cfg.Clock,
		after: cfg.After,
		log:   cfg.Log,
		wake:  make(chan struct{}),
		held:  map[string]*held{},
	}
	if g.clock == nil {
		g.clock = time.Now
	}
	if g.after == nil {
		g.after = time.After
	}
	if g.log == nil {
		g.log = slog.New(slog.DiscardHandler)
	}
	if cfg.Robosled == "" {
		g.latched, g.reason = true, ReasonNotInstalled
		close(g.wake)
		g.log.Warn("robosled is not installed; runners start without the memory budget")
		return g
	}
	g.sweep(context.Background())
	return g
}

// args is the request's command line after the robosled path: --age is the
// time since the job was queued at GitHub, so the request takes its place in
// robosled's arrival order; none for a zero queued.
func (g *Gate) args(queued time.Time) []string {
	a := []string{"run", "--restart=no", "--label", g.cfg.Label}
	if g.cfg.Size != nil {
		a = append(a, g.cfg.Size()...)
	}
	if !queued.IsZero() {
		a = append(a, "--age", fmt.Sprint(max(g.clock().Sub(queued).Milliseconds(), 0)))
	}
	return append(a, "--", g.cfg.Self, "hold")
}

// Bind waits, beside a parked runner, until robosled admits it, and reports
// whether to wake it: true once admitted, and on every path that fails open
// (the gate latched, the request could not start or ended before it was
// admitted) and on Stop. ctx is the runner's own: when it ends, or after
// GiveUp, the request is withdrawn and Bind returns false. An admission that
// arrives after that is closed at once.
func (g *Gate) Bind(ctx context.Context, runner string, queued time.Time) bool {
	g.mu.Lock()
	stopped := g.stopped
	g.mu.Unlock()
	if stopped || !g.Budgeted() {
		return ctx.Err() == nil
	}
	p, err := g.cfg.Start(g.cfg.Robosled, g.args(queued))
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			g.latch(ReasonNotInstalled, err)
		case !passing(err):
			g.latch(ReasonStart, err)
		case ctx.Err() == nil:
			g.unbudgeted(ctx, runner, ReasonStart, slog.String("error", err.Error()))
		}
		return ctx.Err() == nil
	}
	g.mu.Lock()
	g.parked++
	wake := g.wake
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.parked--
		g.mu.Unlock()
	}()
	giveUp := g.after(GiveUp)
	admitted := p.Admitted()
	var ended <-chan int         // set once no grant can come
	var noGrant <-chan time.Time // then too: the child's time to end by itself
	for {
		select {
		case grant, ok := <-admitted:
			if ok {
				return g.admitted(ctx, runner, p, grant)
			}
			admitted, ended, noGrant = nil, p.Done(), g.after(noGrantGrace)
		case status := <-ended:
			return g.endedFirst(ctx, runner, status)
		case <-noGrant:
			g.abandon(p)
			g.unbudgeted(ctx, runner, "no grant")
			return true
		case <-ctx.Done():
			g.abandon(p)
			return false
		case <-wake: // Stop, or a latch
			g.abandon(p)
			return ctx.Err() == nil
		case <-giveUp:
			g.log.Warn("robosled did not admit the runner within 6 hours; withdrawing its request", slog.String("runner", runner))
			g.abandon(p)
			return false
		}
	}
}

// passing reports whether a failed start says nothing about robosled: the
// machine was out of descriptors, processes or memory, and the next may do.
func passing(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.ENOMEM)
}

// admitted records an admission, unless ctx ended first: then the hold is
// closed at once.
func (g *Gate) admitted(ctx context.Context, runner string, p Proc, grant Grant) bool {
	g.mu.Lock()
	if ctx.Err() != nil {
		g.mu.Unlock()
		p.Close()
		return false
	}
	trimCtx, ended := context.WithCancel(context.Background())
	h := &held{proc: p, unbudgeted: grant.Unbudgeted, ended: ended}
	g.held[runner] = h
	if grant.Unbudgeted != "" {
		g.lastUnbg = grant.Unbudgeted
	}
	g.mu.Unlock()
	if grant.Unbudgeted != "" {
		g.log.Warn("robosled ran the hold without the budget", slog.String("runner", runner), slog.String("unbudgeted", grant.Unbudgeted))
	} else {
		g.log.Info("robosled admitted the runner", slog.String("runner", runner), slog.String("hold", grant.Hold))
	}
	go g.watch(runner, h)
	if g.cfg.TrimTo != "" && grant.Unbudgeted == "" {
		go g.trim(trimCtx, runner, grant.Hold)
	}
	return true
}

// endedFirst handles a request whose child ended before it was admitted. A
// usage exit latches the gate; any other status (75: the owner cancelled the
// ticket) wakes this runner without the budget. Either way it is woken.
func (g *Gate) endedFirst(ctx context.Context, runner string, status int) bool {
	if status == exitUsage {
		g.latch(ReasonTooOld, fmt.Errorf("robosled exited %d: it refused the pool's request", status))
		return true
	}
	g.unbudgeted(ctx, runner, fmt.Sprintf("exit %d", status))
	return true
}

// unbudgeted records a runner woken without the budget, and why, unless ctx
// ended first: then its Unbind may have run, and nothing would remove it.
func (g *Gate) unbudgeted(ctx context.Context, runner, reason string, more ...any) {
	g.log.Warn("the robosled request was not admitted; waking the runner without the budget",
		append([]any{slog.String("runner", runner), slog.String("reason", reason)}, more...)...)
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	g.held[runner] = &held{unbudgeted: reason}
	g.lastUnbg = reason
}

// abandon withdraws a request nobody waits for any more, and closes the hold
// if robosled admits it anyway.
func (g *Gate) abandon(p Proc) {
	p.Withdraw()
	go func() {
		admitted := p.Admitted()
		for {
			select {
			case _, ok := <-admitted:
				if ok {
					p.Close()
				}
				admitted = nil
			case <-p.Done():
				return
			}
		}
	}()
}

// watch marks a held runner's hold lost when its child ends before Unbind.
func (g *Gate) watch(runner string, h *held) {
	<-h.proc.Done()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held[runner] == h {
		h.lost = true
		g.log.Warn("the runner's hold ended before the runner", slog.String("runner", runner))
	}
}

// latch sets the unbudgeted latch with the binary's stat as it is now.
func (g *Gate) latch(reason string, err error) {
	fi, _ := os.Stat(g.cfg.Robosled)
	g.mu.Lock()
	if !g.stopped && !g.latched {
		close(g.wake)
	}
	g.latched, g.reason, g.binary = true, reason, fi
	g.mu.Unlock()
	g.log.Error("robosled is off: jobs run without its memory budget until the robosled binary changes",
		slog.String("reason", reason), slog.String("error", err.Error()))
}

// Budgeted reports whether runners park for robosled. While latched it checks
// the binary's stat (device, inode, size, mtime) and clears the latch when it
// changed. With no robosled found it never clears.
func (g *Gate) Budgeted() bool {
	g.mu.Lock()
	if !g.latched {
		g.mu.Unlock()
		return true
	}
	path, before := g.cfg.Robosled, g.binary
	g.mu.Unlock()
	if path == "" {
		return false
	}
	now, _ := os.Stat(path)
	if sameBinary(before, now) {
		return false
	}
	g.mu.Lock()
	if g.latched && g.binary == before {
		g.latched, g.reason, g.binary = false, "", nil
		if !g.stopped {
			g.wake = make(chan struct{})
		}
		g.log.Info("robosled changed; runners park for the memory budget again")
	}
	g.mu.Unlock()
	return true
}

// sameBinary reports whether two stats name the same, unchanged file; two
// missing files are the same.
func sameBinary(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// Unbind closes runner's hold. An unknown or still-waiting name is a no-op.
func (g *Gate) Unbind(runner string) {
	g.mu.Lock()
	h, ok := g.held[runner]
	delete(g.held, runner)
	g.mu.Unlock()
	if ok && h.proc != nil {
		h.ended()
		h.proc.Close()
	}
}

// Stop withdraws every waiting request, as a latch does: each Bind returns
// true, so its runner is woken without the budget. Later Binds start none.
func (g *Gate) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.stopped && !g.latched {
		close(g.wake)
	}
	g.stopped = true
}

// Close stops the gate, then unbinds every held runner.
func (g *Gate) Close() {
	g.Stop()
	g.mu.Lock()
	names := make([]string, 0, len(g.held))
	for name := range g.held {
		names = append(names, name)
	}
	g.mu.Unlock()
	for _, name := range names {
		g.Unbind(name)
	}
}

// Health is the gate's state now; a changed binary clears the latch first.
func (g *Gate) Health() Health {
	g.Budgeted()
	g.mu.Lock()
	defer g.mu.Unlock()
	h := Health{Parked: g.parked, Held: len(g.held), LastUnbudgeted: g.lastUnbg}
	lost := false
	for _, r := range g.held {
		if r.unbudgeted != "" {
			h.Unbudgeted++
		}
		lost = lost || r.lost
	}
	switch {
	case g.latched:
		h.State, h.Reason = "unbudgeted", g.reason
	case h.Parked > 0:
		h.State = "parked"
	case h.Held > 0:
		h.State = "held"
	default:
		h.State = "idle"
	}
	if !g.latched && lost {
		h.Reason = ReasonHoldLost
	}
	return h
}
