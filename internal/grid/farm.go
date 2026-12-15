package grid

import "rungrid/internal/ledger"

// Job is the truth about a run that only the worker knows.
type Job struct {
	Dur    int32 // seconds the test really takes
	Crashy bool  // adversarial tenant: first attempt kills its host near the end
}

// Attempt is one worker executing one attempt of one run.
type Attempt struct {
	run       *Run
	region    *Region
	fence     Fence
	start     Time
	end       Time
	timedOut  bool
	crashAt   Time // worker dies; 0 = never
	zombieAt  Time // a dead worker comes back and reports; 0 = never
	stallFrom Time
	stallTo   Time
	dup       bool
	dupSent   bool
	acked     bool
	cancelled bool
}

// Farm is the set of simulated workers. It misbehaves on command (crash,
// stall, report twice, come back after being presumed dead) and by seeded
// background rates. A worker's claim about time is never trusted by regions.
type Farm struct {
	w        *World
	jobs     map[int64]*Job
	attempts map[int64]*Attempt
	Kills    int64
}

func newFarm(w *World) *Farm {
	return &Farm{w: w, jobs: map[int64]*Job{}, attempts: map[int64]*Attempt{}}
}

func (f *Farm) Register(a Arrival) { f.jobs[a.ID] = &Job{Dur: a.DurSec, Crashy: a.Crashy} }

func splitmix(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	return x ^ (x >> 31)
}

// rnd is a stateless seeded uniform in [0,1): the same (seed, run, attempt,
// salt) always gives the same number, whatever order events happen in.
func rnd(seed uint64, id int64, att int, salt uint64) float64 {
	x := splitmix(seed ^ splitmix(uint64(id)*0x9E3779B97F4A7C15^uint64(att)<<40^salt<<56))
	return float64(x>>11) / float64(1<<53)
}

// Start begins an attempt. limit > 0 stops the run after that many seconds.
func (f *Farm) Start(r *Region, run *Run, limit Time) {
	job := f.jobs[run.ID]
	if job == nil {
		job = &Job{Dur: 240}
	}
	now := f.w.Clock.Now()
	dur := Time(job.Dur)
	timedOut := false
	if limit > 0 && dur > limit {
		dur, timedOut = limit, true
	}
	if dur < 1 {
		dur = 1
	}
	cfg := f.w.Cfg.Faults
	seed := f.w.Cfg.Seed
	a := &Attempt{run: run, region: r, fence: run.fence(), start: now, end: now + dur, timedOut: timedOut}
	if job.Crashy && run.Attempt == 1 {
		a.crashAt = now + Time(0.95*float64(dur))
		if a.crashAt <= now {
			a.crashAt = now + 1
		}
	} else if rnd(seed, run.ID, run.Attempt, 1) < cfg.PCrash {
		frac := 0.1 + 0.8*rnd(seed, run.ID, run.Attempt, 2)
		a.crashAt = now + max(1, Time(frac*float64(dur)))
		if rnd(seed, run.ID, run.Attempt, 3) < cfg.PZombie {
			a.zombieAt = a.crashAt + 300 + Time(rnd(seed, run.ID, run.Attempt, 4)*900)
		}
	}
	if rnd(seed, run.ID, run.Attempt, 5) < cfg.PStall {
		frac := 0.1 + 0.8*rnd(seed, run.ID, run.Attempt, 6)
		a.stallFrom = now + Time(frac*float64(dur))
		a.stallTo = a.stallFrom + cfg.StallMin + Time(rnd(seed, run.ID, run.Attempt, 7)*float64(cfg.StallMax-cfg.StallMin))
	}
	a.dup = rnd(seed, run.ID, run.Attempt, 8) < cfg.PDup
	f.attempts[run.ID] = a
	f.w.Clock.At(a.end, func() { f.finish(a) })
	if a.zombieAt > 0 {
		f.w.Clock.At(a.zombieAt, func() { f.deliver(a, a.zombieAt) })
	}
}

func (f *Farm) crashedBy(a *Attempt, t Time) bool { return a.crashAt > 0 && a.crashAt <= t }

func (f *Farm) finish(a *Attempt) {
	if a.cancelled || f.crashedBy(a, a.end) {
		return
	}
	at := a.end
	if a.stallFrom > 0 && at >= a.stallFrom && at < a.stallTo {
		f.w.Clock.At(a.stallTo, func() { f.deliver(a, a.end) })
		return
	}
	f.deliver(a, at)
}

// deliver sends the completion report. A worker retries until the region
// answers, so a dead region delays the report but never loses it.
func (f *Farm) deliver(a *Attempt, endedAt Time) {
	if a.cancelled {
		return
	}
	r := a.region
	if !r.alive {
		f.w.Clock.After(60, func() { f.deliver(a, endedAt) })
		return
	}
	r.OnComplete(a.run.ID, a.fence, endedAt, a.timedOut)
	// The report is acknowledged only once the region has made it durable. A
	// worker that is not acknowledged reports again, so a crash between
	// "settled in memory" and "in the ledger" cannot lose the settlement.
	r.afterFlush(func() { a.acked = true })
	f.w.Clock.After(60, func() {
		if !a.acked && !a.cancelled {
			f.deliver(a, endedAt)
		}
	})
	if a.dup && !a.dupSent {
		a.dupSent = true
		d := 1 + Time(rnd(f.w.Cfg.Seed, a.run.ID, a.fence.Attempt, 9)*3)
		f.w.Clock.After(d, func() { f.deliver(a, endedAt) })
	}
}

// Beat reports whether the run's current worker is alive and talking.
func (f *Farm) Beat(run *Run) bool {
	a := f.attempts[run.ID]
	if a == nil || a.fence != run.fence() || a.cancelled {
		return false
	}
	now := f.w.Clock.Now()
	if now >= a.end || f.crashedBy(a, now) {
		return false // a finished worker does not heartbeat, even if its report is not delivered yet
	}
	if a.stallFrom > 0 && now >= a.stallFrom && now < a.stallTo {
		return false
	}
	return true
}

// Cancel tells the worker to stop (pre-emption). Not used for lost workers:
// if one of those comes back it must be fenced, not silenced.
func (f *Farm) Cancel(run *Run) {
	if a := f.attempts[run.ID]; a != nil && a.fence == run.fence() {
		a.cancelled = true
	}
}

// Reconcile is what a restarted region tells the worker hosts: stop every
// attempt of mine that is not one I recovered as running. Such a worker was
// started inside the group-commit window the crash lost, so the region has no
// record of it, has given its slot to someone else, and will start the run
// again. Its report would be fenced anyway; stopping it frees the slot.
// Returns how many workers were stopped.
func (f *Farm) Reconcile(r *Region) int {
	n := 0
	for id, a := range f.attempts {
		if a.region != r || a.cancelled {
			continue
		}
		if run := r.runs[id]; run != nil && run.State == ledger.RRunning && run.fence() == a.fence {
			continue
		}
		a.cancelled = true
		n++
	}
	return n
}

// KillWorker makes the worker on a slot die now.
func (f *Farm) KillWorker(s *Slot) bool {
	if s.Run == nil {
		return false
	}
	a := f.attempts[s.Run.ID]
	if a == nil || a.fence != s.Run.fence() || a.cancelled {
		return false
	}
	now := f.w.Clock.Now()
	if a.crashAt == 0 || a.crashAt > now {
		a.crashAt = now
	}
	f.Kills++
	return true
}

// Forget drops the truth about a finished run.
func (f *Farm) Forget(id int64) { delete(f.attempts, id); delete(f.jobs, id) }
