package supervisor

import (
	"context"
	"slices"
	"time"

	"github.com/shuntman/shuntman/internal/machine"
	"github.com/shuntman/shuntman/internal/order"
	"github.com/shuntman/shuntman/internal/runner"
)

// The spillover gate decides how many new container jobs of a repository this
// machine offers to take, from what the repository's variables say of the other
// machines (offer). None of its rules waits for a time to pass: a machine that
// is asleep, full or gone does not count, and the capacity follows at the next
// read. A read that fails holds nothing back.

const (
	spillEvery = time.Minute
	// orderEvery is how often the order set on this machine is read.
	orderEvery = 15 * time.Second
	// peerMaxAge is how long a heartbeat counts here, in seconds: longer than an
	// awake machine's gets, which is the period (heartbeat.Every, 120), the time
	// to the next read (spillEvery, 60) and a write that timed out and was tried
	// again (45). It serves only machines that vanish: one that sleeps or stops
	// withdraws its own. route's is longer, because it falls back to a hosted
	// runner, which costs money.
	peerMaxAge = 240
)

// peer is another machine as its heartbeat for the repository shows it, or this
// one.
type peer struct {
	machine, arch string
	epoch         int64
	free          int
}

func peersOf(vars map[string]string) []peer {
	var out []peer
	for k, v := range vars {
		m, isKey := machine.VarMachine(k)
		if epoch, _, free, arch, ok := machine.ParseValue(v); isKey && ok {
			out = append(out, peer{machine: m, arch: arch, epoch: epoch, free: free})
		}
	}
	return out
}

// available reports whether the machine could take jobs when it last said so,
// and that was lately. A withdrawn heartbeat never is.
func (p peer) available(now int64) bool {
	return machine.Fresh(p.epoch, now) && now-p.epoch <= peerMaxAge
}

// offer is how many new jobs self offers to take, of slots free ones of which
// robosled has memory for room:
//
//   - none while an available machine earlier in the order has room;
//   - no more than room while any available machine has room, with no order too:
//     a job taken without room only waits here;
//   - every free slot otherwise. Capping it then would keep all jobs at GitHub
//     for as long as one local command waits for memory.
//
// With arch, for the jobs tied to it, only that architecture's machines count.
// why says in words for the owner why it is none of slots, at least one; it is
// empty otherwise. robosled says no more than that it has no room: a command that
// waits for it or a quiet one makes it 0 with memory free.
func offer(o order.Order, self, arch string, peers []peer, room, slots int, now int64) (n int, why string) {
	n = slots
	first := ""
	for _, p := range peers {
		if p.machine == self || p.free == 0 || !p.available(now) || (arch != "" && p.arch != arch) {
			continue
		}
		if len(o.Machines) > 0 && o.Compare(p.machine, self) < 0 {
			if first == "" || o.Compare(p.machine, first) < 0 {
				first = p.machine
			}
		}
		n = min(slots, room)
	}
	switch {
	case first != "":
		return 0, first + " comes before this machine in the order and has room"
	case n == 0:
		return 0, "robosled has no room for one more job now, and another machine has room"
	}
	return n, ""
}

// spill keeps pr.peers and pr.order current until pr ends: every spillEvery, and
// once as soon as a new order is set here, it reads the repository's variables.
// An order set here that is later than the repository's is published, and
// followed only then: two machines on different orders could each leave a job to
// the other.
func (pr *project) spill() {
	s := pr.s
	failing := false
	var unpublished runner.FailureLog
	var tried int64
	for n := 0; ; n++ {
		mine := s.ownOrder()
		if n%int(spillEvery/orderEvery) == 0 || mine.SetMS > tried {
			tried = mine.SetMS
			o, why := pr.order, "" // only this goroutine writes pr.order
			ctx, cancel := context.WithTimeout(pr.ctx, callTimeout)
			vars, err := s.deps.GitHub.Variables(ctx, pr.repo)
			if (err != nil) != failing && pr.ctx.Err() == nil {
				failing = err != nil
				if failing {
					pr.log.Warn("reading the repository's variables failed; no other machine holds this one back", "error", err.Error())
				} else {
					pr.log.Info("reading the repository's variables again")
				}
			}
			if err != nil && mine.SetMS > o.SetMS {
				why = "the repository's variables cannot be read, so the machine order set here can be neither checked nor published there: " + err.Error()
			}
			if err == nil {
				o = order.ParseVar(vars[order.VarName], s.deps.Clock.Now())
				if mine.SetMS > o.SetMS {
					if err := s.deps.GitHub.SetVariable(ctx, pr.repo, order.VarName, mine.Var()); err != nil {
						why = "publishing the machine order set here failed, and no machine follows it until it is out: " + err.Error()
					} else {
						o = mine
					}
				}
				if why == "" && unpublished.Recovered() {
					pr.log.Info("the machine order set here is published, or a later one is in its place")
				}
			}
			cancel()
			if why != "" && unpublished.Failed(s.deps.Clock.Now()) {
				pr.log.Warn("the machine order set here is not known to be published; trying again every minute", "error", why)
			}
			pr.mu.Lock()
			pr.peers, pr.order, pr.orderErr = peersOf(vars), o, why
			pr.mu.Unlock()
			s.requestCapacity()
		}
		if !pr.sleep(orderEvery) {
			return
		}
	}
}

// ownOrder is the order set on this machine, none when its file cannot be
// read, which is logged when it starts and when the reason changes.
func (s *Supervisor) ownOrder() order.Order {
	o, err := order.Load(s.deps.StateDir, s.deps.Clock.Now())
	why := ""
	if err != nil {
		why = err.Error()
	}
	s.mu.Lock()
	first := why != s.orderErr
	s.orderErr = why
	s.mu.Unlock()
	if first && why != "" {
		s.log.Warn("the machine order set here is not used", "error", why)
	}
	return o
}

// Fleet is what the pool last read of the machine order and of every machine,
// this one included.
type Fleet struct {
	// Order is the latest order seen; nil when none was ever set.
	Order    *order.Order   `json:"order"`
	Machines []MachineState `json:"machines"`
}

// MachineState is one machine by its newest heartbeat in any served repository.
type MachineState struct {
	Machine   string `json:"machine"`
	Arch      string `json:"arch"`
	Available bool   `json:"available"`
	Free      int    `json:"free"`
	// SeenUnix is the heartbeat's time, 0 for one withdrawn.
	SeenUnix int64 `json:"seen_unix"`
}

// fleet sums up the projects' last reads. A heartbeat ahead of the clock is a
// forger's, and never hides the machine's real one.
func fleet(prs []*project, now int64) *Fleet {
	f := &Fleet{Machines: []MachineState{}}
	newest := map[string]peer{}
	for _, pr := range prs {
		pr.mu.Lock()
		peers, o := pr.peers, pr.order
		pr.mu.Unlock()
		if o.SetMS > 0 && (f.Order == nil || o.SetMS > f.Order.SetMS) {
			f.Order = &o
		}
		for _, p := range peers {
			if had, ok := newest[p.machine]; p.epoch-now <= machine.MaxAhead && (!ok || p.epoch > had.epoch) {
				newest[p.machine] = p
			}
		}
	}
	for _, p := range newest {
		m := MachineState{Machine: p.machine, Arch: p.arch, Available: p.available(now), SeenUnix: p.epoch}
		if m.Available {
			m.Free = p.free
		}
		f.Machines = append(f.Machines, m)
	}
	var o order.Order
	if f.Order != nil {
		o = *f.Order
	}
	slices.SortFunc(f.Machines, func(a, b MachineState) int { return o.Compare(a.Machine, b.Machine) })
	return f
}
