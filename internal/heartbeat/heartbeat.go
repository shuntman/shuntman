// Package heartbeat tells GitHub that this machine can take jobs. For every
// project that is healthy it keeps one repository variable,
// SHUNTMAN_HB_<MACHINE>, at "<unix epoch> <slots> <free> <arch>"
// (machine.Value); the routing action in a workflow treats a fresh value as
// "a machine of that architecture is available". <free> is the slots this
// machine would fill now, which the pools of the other machines of the same
// architecture read to wait while one earlier in the marker's order has room.
// A machine that can start no job says so at once: the value of a project that
// is no longer healthy is withdrawn (machine.Withdrawn), and every value when
// Docker goes down, the machine goes to sleep or the pool stops.
//
// The heartbeat runs inside the pool process, under the context of the
// process, so when the pool dies the heartbeats stop with it and age out.
package heartbeat

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/shuntman/shuntman/internal/machine"
	"github.com/shuntman/shuntman/internal/power"
	"github.com/shuntman/shuntman/internal/supervisor"
)

// Every is the heartbeat period.
const Every = 120 * time.Second

// wakeGap is the least time between a beat and one a wake asks for: free slots
// that come and go in a burst cost one write, made at most wakeGap after the
// wake. A failed beat is tried again once after it.
const wakeGap = 15 * time.Second

// checkEvery is how often the pool's own state is looked at, in memory, for a
// project that stopped or started being healthy.
const checkEvery = 5 * time.Second

// macOS waits 30 s before it sleeps unanswered: a write it may interrupt and
// the withdrawal after it fit into that.
const writeWithin, withdrawWithin = 15 * time.Second, 10 * time.Second

// VarWriter sets a repository variable. *github.Client satisfies it.
type VarWriter interface {
	SetVariable(ctx context.Context, repo, name, value string) error
}

// Config configures Run.
type Config struct {
	// Every is the period (the package constant Every in production).
	Every time.Duration
	// Snapshot reports the pool's state (supervisor.Supervisor.Snapshot).
	Snapshot func() supervisor.Snapshot
	Vars     VarWriter
	// Wake asks for a beat within wakeGap of each receive
	// (supervisor.Supervisor.Wake: the free slots crossed 0). Nil never wakes.
	Wake <-chan struct{}
	// Power is the machine's sleeps and wakes (power.Watch); nil has none.
	// SetAwake passes each on to the pool (supervisor.Supervisor.SetAwake).
	Power    <-chan power.Event
	SetAwake func(awake bool)
	// Now and After are the clock; nil means time.Now and time.After.
	Now   func() time.Time
	After func(d time.Duration) <-chan time.Time
	// Fatal, if set, is asked about every failed write while the context is
	// live. It returns true when err means the GitHub login is lost, GitHub
	// refusing a token read again (supervisor.Supervisor.FailOnLoginLoss),
	// which ends the process; Run then returns, because no later write can
	// succeed. A token gh cannot give just now is not that: the write is
	// logged and the next beat tries again.
	Fatal func(err error) bool
	// Log receives write failures; nil discards them.
	Log *slog.Logger
}

// beater is one Run. live holds, by repository, the value that withdraws the
// heartbeat this run wrote there, under the variable called name.
type beater struct {
	Config
	name string
	live map[string]string
}

// Run beats once at once and then cfg.Every after the last beat, until ctx ends or Fatal
// reports a lost login. A beat writes the variable of this machine to every
// healthy project (serving). From a sleep until the machine is fully awake
// nothing is written.
func Run(ctx context.Context, cfg Config) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	b := &beater{Config: cfg, live: map[string]string{}}
	defer func() {
		b.withdraw(ctx, nil)
		if cfg.Power != nil {
			go func() { // the drain may outlast this: the machine must not wait for an answer
				for e := range cfg.Power {
					e.Answer()
				}
			}()
		}
	}()
	next, check := cfg.After(0), cfg.After(checkEvery)
	var soon <-chan time.Time // the beat asked for before next
	var last time.Time
	asleep, failed := false, false
	for {
		due, early := false, false
		select {
		case <-ctx.Done():
			return
		case e := <-cfg.Power:
			cfg.SetAwake(e.Awake)
			asleep, next, check, soon = !e.Awake, nil, nil, nil
			if asleep {
				b.withdraw(ctx, nil)
			} else {
				next, check = cfg.After(0), cfg.After(checkEvery)
			}
			e.Answer()
			continue
		case <-cfg.Wake:
			early = !asleep
		case <-check:
			check = cfg.After(checkEvery)
			now := serving(cfg.Snapshot())
			b.withdraw(ctx, now)
			early = len(now) > len(b.live)
		case <-next:
			due = true
		case <-soon:
			due = true
		}
		if early && soon == nil {
			soon = cfg.After(last.Add(wakeGap).Sub(cfg.Now()))
		}
		if !due {
			continue
		}
		next, soon = cfg.After(cfg.Every), nil // whichever came, this beat serves both
		last = cfg.Now()
		ok, lost := b.beat(ctx)
		if lost {
			clear(b.live) // no write can succeed
			return
		}
		if !ok && !failed {
			soon = cfg.After(wakeGap)
		}
		failed = !ok
	}
}

// serving is the repositories whose container class takes jobs now: none
// unless Docker answers, and none in probe mode (a probe serves a repository
// under its own names and must not attract the real workflows). A docker-class
// project never counts: the routing action routes the <identity>-local jobs
// only, so a healthy docker class must not advertise a container class that is
// down.
func serving(snap supervisor.Snapshot) map[string]bool {
	repos := map[string]bool{}
	for _, p := range snap.Projects {
		if snap.Docker && !snap.Probe && p.Healthy && !p.DockerClass {
			repos[p.Repo] = true
		}
	}
	return repos
}

// withdraw takes back the heartbeats of the repositories not in keep, once: one
// that fails ages out instead. It outlives ctx, by withdrawWithin at most.
func (b *beater) withdraw(ctx context.Context, keep map[string]bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), withdrawWithin)
	defer cancel()
	var wg sync.WaitGroup
	for repo, v := range b.live {
		if keep[repo] {
			continue
		}
		delete(b.live, repo)
		wg.Go(func() {
			if err := b.Vars.SetVariable(ctx, repo, b.name, v); err != nil {
				b.Log.Warn("withdrawing the heartbeat failed; it ages out", "repo", repo, "variable", b.name, "error", err.Error())
			}
		})
	}
	wg.Wait()
}

// beat writes one round of heartbeats. It reports whether every write
// succeeded, and whether the login is lost and Run must stop.
func (b *beater) beat(ctx context.Context) (ok, lost bool) {
	snap, log := b.Snapshot(), b.Log
	repos := serving(snap)
	if len(repos) == 0 {
		return true, false
	}
	// Only a name and a value the routing accepts reach GitHub.
	name, err := machine.VarName(snap.Machine)
	if err != nil {
		log.Debug("no heartbeat", "reason", err.Error())
		return true, false
	}
	v, valid := machine.Value(b.Now().Unix(), snap.Slots, snap.Free, snap.Arch)
	if !valid {
		log.Debug("no heartbeat: nothing the routing accepts", "slots", snap.Slots, "arch", snap.Arch)
		return true, false
	}
	b.name, ok = name, true
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		if ctx.Err() != nil || len(b.Power) > 0 {
			return ok, false
		}
		b.live[repo], _ = machine.Value(machine.Withdrawn, snap.Slots, 0, snap.Arch)
		wctx, cancel := context.WithTimeout(ctx, writeWithin)
		err := b.Vars.SetVariable(wctx, repo, name, v)
		cancel()
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return ok, false // the process is stopping; this is not a lost login
		}
		if b.Fatal != nil && b.Fatal(err) {
			log.Error("heartbeat stopped: the GitHub login is lost", "repo", repo, "error", err.Error())
			return false, true
		}
		ok = false
		log.Warn("heartbeat write failed", "repo", repo, "variable", name, "error", err.Error())
	}
	return ok, false
}
