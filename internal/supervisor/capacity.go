package supervisor

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/shuntman/shuntman/internal/admit"
	"github.com/shuntman/shuntman/internal/runner"
)

// Each project's listener advertises a capacity to GitHub with every message
// request (the scale set's maximum runners), and GitHub assigns the scale set
// no more jobs than that. The slots are shared by every project, so a fixed
// capacity of all the slots let GitHub assign each project jobs the Mac had
// no slot for; an assigned job no runner acquires within 5 minutes is
// completed as canceled and reissued. The capacity is therefore the slots the
// project could use now: the free slots, plus its own runners and survivors,
// whose jobs are already assigned to it. It is advertised again whenever a
// slot is taken or given back, and is 0 while the project drains. A change ends
// the open message request, so it reaches GitHub at once (promptSession).

// requestCapacity asks capacities to advertise every capacity again. It never
// blocks, so the slots' OnChange may call it under a Scaler's lock.
func (s *Supervisor) requestCapacity() {
	select {
	case s.capacity <- struct{}{}:
	default:
	}
}

// admitsEvery is how often readAdmits reads robosled; admitsFresh how long a
// value read counts.
const admitsEvery, admitsFresh = 15 * time.Second, 60 * time.Second

// readAdmits reads robosled's mem.admits_mib every admitsEvery until life
// ends, and asks capacities to look again. A failed read keeps the last value,
// which counts until it is admitsFresh old, and is logged as
// runner.FailureLog says, as is the recovery.
func (s *Supervisor) readAdmits(life context.Context) {
	var failures runner.FailureLog
	for {
		counts := s.accounted() // before the read: a job admitted during it may be in neither
		mib, err := admit.AdmitsMiB(life, s.deps.Robosled)
		if err == nil {
			s.mu.Lock()
			s.admitsMiB, s.admitsAt, s.admitsCounts = mib, s.deps.Clock.Now(), counts
			s.mu.Unlock()
		}
		switch {
		case life.Err() != nil:
		case err != nil:
			if failures.Failed(s.deps.Clock.Now()) {
				s.log.Warn("reading robosled's status failed; its memory soon stops capping the free slots", "error", err.Error())
			}
		case failures.Recovered():
			s.log.Info("reading robosled's status again")
		}
		s.requestCapacity()
		select {
		case <-life.Done():
			return
		case <-s.deps.Clock.After(admitsEvery):
		}
	}
}

// accounted is how many of the slots in use hold a runner whose memory
// robosled knows of: one it admitted, or one that runs outside its budget.
func (s *Supervisor) accounted() int {
	s.mu.Lock()
	n, prs := 0, s.projectList()
	for _, e := range s.survivors {
		if e.held {
			n++
		}
	}
	s.mu.Unlock()
	for _, pr := range prs {
		if pr.docker {
			continue
		}
		for _, sc := range pr.scalers() {
			n += sc.Settled()
		}
	}
	return n
}

// free is the container slots a job could take now: the free slots, and no
// more than robosled's admits_mib holds a container's share of while it is
// fresh, less the runners started that it does not know of yet. Without one it
// is the free slots, as on a Mac without robosled.
func (s *Supervisor) free(slots *runner.Slots) int {
	return min(slots.Free(), s.room(slots))
}

// room is free's limit by robosled, no limit without a fresh reading.
func (s *Supervisor) room(slots *runner.Slots) int {
	per := s.memoryPerJob() >> 20
	s.mu.Lock()
	mib, at, counts := s.admitsMiB, s.admitsAt, s.admitsCounts
	s.mu.Unlock()
	if !at.IsZero() && s.deps.Clock.Now().Sub(at) < admitsFresh && per > 0 {
		return max(int(mib/per)-max(slots.InUse()-counts, 0), 0)
	}
	return math.MaxInt
}

// Wake receives once the free container slots (free) have crossed 0, either
// way, so the heartbeat tells the other Macs soon (heartbeat.Config.Wake).
func (s *Supervisor) Wake() <-chan struct{} { return s.wake }

// capacities advertises every project's capacity on each request, until life
// ends. Every slot taken or given back requests it, so it also sees the free
// slots cross 0.
func (s *Supervisor) capacities(life context.Context) {
	s.mu.Lock()
	slots := s.slots
	s.mu.Unlock()
	free := s.free(slots) > 0
	for {
		select {
		case <-life.Done():
			return
		case <-s.capacity:
		}
		if now := s.free(slots) > 0; now != free {
			free = now
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
		s.mu.Lock()
		prs := s.projectList()
		s.mu.Unlock()
		for _, pr := range prs {
			for _, st := range pr.sets {
				st.advertise()
			}
		}
	}
}

// newJobs is how many jobs st would take beside those it has: the free slots
// of its class, within the cap on jobs, and no more than the gate lets it
// (offer, spill.go); the docker class reads no other machine. A docker project
// whose base builds takes none: no clone of it starts until the build ends. A
// machine that sleeps takes none (SetAwake). why says why it is none, as offer
// does. It takes the supervisor's lock: never call it under the project's mu.
func (st *scaleSet) newJobs() (n int, why string) {
	if st.s.asleep.Load() {
		return 0, "this machine is asleep, or not fully awake yet"
	}
	if st.building.Load() {
		return 0, "its VM image is being built"
	}
	s, free := st.s, st.slots.Free()
	if free == 0 {
		why = "no slot is free"
		if st.docker {
			why = "no docker VM slot is free"
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.jobsMax > 0 {
			why += " (docker VMs and containers share the cap on jobs)"
		}
		return 0, why
	}
	st.mu.Lock()
	peers, o := st.peers, st.order
	st.mu.Unlock()
	return offer(o, strings.ToUpper(s.machine.Name), st.arch, peers, min(free, s.room(st.slots)), free, s.deps.Clock.Now().Unix())
}

// capacity is the slots st could use now: newJobs, plus its runners and
// survivors, at most every slot. It takes the supervisor's and the scaler's
// locks: never call it under the project's mu.
func (st *scaleSet) capacity() int {
	own := 0
	if !st.docker {
		own = st.s.survivorsOf(st.owner)
	}
	st.mu.Lock()
	sc := st.scaler
	st.mu.Unlock()
	if sc != nil {
		own += len(sc.Held())
	}
	n, _ := st.newJobs()
	return min(n+own, st.slots.Cap())
}

// advertise has GitHub told st's capacity, 0 while the project drains or the
// machine sleeps (SetAwake): a change of it ends the open poll.
func (st *scaleSet) advertise() {
	c := st.capacity()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.draining || st.s.asleep.Load() {
		c = 0
	}
	if c == st.advertised {
		return
	}
	st.log.Debug("advertising the scale set's capacity", "max_runners", c)
	st.advertised = c
	if st.endPoll != nil {
		st.endPoll()
	}
}
