package grid

import (
	"fmt"

	"rungrid/internal/ledger"
	"rungrid/internal/simclock"
)

// Arrival is one request to run a test, produced by the load generator.
type Arrival struct {
	ID     int64
	T      Time
	Tenant int32
	Proj   int32 // project node
	Type   ResType
	EstMin int32
	// Truth, known to the simulated worker only:
	DurSec int32
	Crashy bool // the tenant's test kills its host on the first attempt
}

// Refusal reasons.
type Refusal int8

const (
	Accepted Refusal = iota
	RefCredits
	RefDebt
	RefBacklog
	RefRegionDown
	RefNoCapacity
	RefWaitTooLong // R4: waited past the promise, refused uncharged
	RefFailedAttempts
	RefBooking
	RefStartCredits
	NRefusal
)

func (r Refusal) String() string {
	return [...]string{"accepted", "insufficient credits in region", "tenant in debt", "backlog full", "region down",
		"no such slots", "waited past max wait", "failed after max attempts", "booking not possible", "no credits to start within max wait"}[r]
}

// Run is one test run inside a region.
type Run struct {
	ID         int64
	T          *Tenant
	P          *Project
	Type       ResType
	EstMin     int32
	Arrive     Time
	EligibleAt Time
	State      ledger.RunState
	Attempt    int
	Epoch      int32 // incarnation of the region that started the current attempt
	Hold       int64
	Slot       *Slot
	StartedAt  Time
	LastHB     Time
	HBSeen     Time // last heartbeat this region itself observed; floors billing
	Urgent     bool
	Booked     *Booking
	hgen       int
	tlGen      int
	hclass     int8
	creditWait bool
	retryAt    Time
	inQ        bool
	runIdx     int
	region     *Region
	paidLost   int
	freeRest   bool
}

// Fence identifies one attempt of a run. The attempt number alone is not
// enough: it is only durable once the attempt's RRunning event is flushed, so a
// region that crashes inside the group-commit window can hand the same number
// out again after it restarts. The incarnation (a counter the region makes
// durable before it comes back) tells the two attempts apart.
type Fence struct {
	Epoch   int32
	Attempt int
}

func (run *Run) fence() Fence { return Fence{Epoch: run.Epoch, Attempt: run.Attempt} }

// Slot is one unit of capacity.
type Slot struct {
	Region  int8
	Type    ResType
	Idx     int
	Run     *Run
	ExpEnd  Time // placement time + Guard*estimate: when we expect it free
	Booking *Booking
}

// Booking reserves N slots of one type for a future window.
type Booking struct {
	ID        int64 // negative
	T         *Tenant
	P         *Project
	Type      ResType
	N         int
	Start     Time
	End       Time
	Cost      int64
	State     ledger.RunState
	Region    *Region
	slots     []*Slot
	freeSlots []*Slot
	Short     int // slots we could not deliver at window start
	IdleSec   int64
}

// Stats counts what happened in a region.
type Stats struct {
	Submitted, Admitted, Started, Done, TimedOut, Lost, Preempted, Failed int64
	Refused                                                               [NRefusal]int64
	Stale, Dup                                                            int64 // reports we fenced or deduplicated
	WaitMax, WaitSum, TenantWaitMax                                       Time
	WaitN                                                                 int64
	AbsorbedMin, BilledMin, BookedMin                                     int64
	Restarts, BilledLost                                                  int64
	OverrunDebtMax                                                        int64
	CrashLost                                                             int64
	Pulls, PullCredits                                                    int64
}

type tstate struct {
	T       *Tenant
	backlog []*Run
	bhead   int
	inHeap  int
	running int
	admits  int
	freeRes int // free restarts granted today
}

func (ts *tstate) blen() int { return len(ts.backlog) - ts.bhead }

// Region is one copy of the service with its own ledger and its own slots.
type Region struct {
	ID    int8
	Name  string
	epoch int32 // this incarnation of the service; 0 until the first restart
	w     *World
	clk   *simclock.Clock
	led   *ledger.Ledger
	pol   *Policy
	dir   *Directory
	alive bool

	slots [NTypes][]*Slot
	free  [NTypes][]*Slot
	busy  [NTypes]int

	heaps      [NTypes][4]runHeap
	timeline   []tlEntry
	tlAge      int
	tlRef      int
	ageAt      Time
	ts         []*tstate
	running    []*Run
	runs       map[int64]*Run // live runs only
	seen       map[int64]bool // idempotency for submissions
	bookings   []*Booking
	active     [NTypes][]*Booking
	activeBy   [NTypes]map[int32]*Booking
	dirty      bool
	flushing   bool
	lastFlush  Time
	flushArmed bool
	acks       []func()

	Stats Stats
	// Recent platform events for the UI.
	Log []string
}

func newRegion(w *World, id int8) *Region {
	r := &Region{ID: id, Name: RegionName(id), w: w, clk: w.Clock, pol: &w.Cfg.Policy, dir: w.Dir, alive: true,
		runs: map[int64]*Run{}, seen: map[int64]bool{}}
	for t := ResType(0); t < NTypes; t++ {
		n := w.Dir.Capacity[id][t]
		r.slots[t] = make([]*Slot, n)
		for i := 0; i < n; i++ {
			s := &Slot{Region: id, Type: t, Idx: i}
			r.slots[t][i] = s
		}
		r.resetFree(t)
	}
	r.ts = make([]*tstate, len(w.Dir.Tenants)+1)
	for _, t := range w.Dir.Tenants {
		r.ts[t.ID] = &tstate{T: t}
	}
	return r
}

func (r *Region) resetFree(t ResType) {
	r.free[t] = r.free[t][:0]
	for i := len(r.slots[t]) - 1; i >= 0; i-- {
		s := r.slots[t][i]
		if s.Run == nil && s.Booking == nil {
			r.free[t] = append(r.free[t], s)
		}
	}
}

func (r *Region) now() Time { return r.clk.Now() }

func (r *Region) logf(format string, a ...any) {
	r.Log = append(r.Log, fmt.Sprintf("%s %s", fmtT(r.now()), fmt.Sprintf(format, a...)))
	if len(r.Log) > 200 {
		r.Log = r.Log[len(r.Log)-100:]
	}
}

func fmtT(t Time) string {
	d := int64(t) / 86400
	s := int64(t) % 86400
	if d > 0 {
		return fmt.Sprintf("d+%d %02d:%02d:%02d", d, s/3600, s%3600/60, s%60)
	}
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s%3600/60, s%60)
}

// Alive reports whether this copy of the service is up.
func (r *Region) Alive() bool { return r.alive }

// Ledger exposes the region's ledger (read-only use by checkers and the UI).
func (r *Region) Ledger() *ledger.Ledger { return r.led }

func (r *Region) bal(a ledger.Acct) int64 { return r.led.Bal(a) }

// markDirty coalesces "pump the scheduler and group-commit the ledger" into
// one event at the end of the current simulated second.
func (r *Region) markDirty() {
	if r.dirty || !r.alive {
		return
	}
	r.dirty = true
	r.clk.At(r.now(), func() {
		r.dirty = false
		if !r.alive {
			return
		}
		r.pump()
		if r.now()-r.lastFlush >= FlushEvery || len(r.acks) > 0 && r.now()-r.lastFlush >= 5 {
			r.flush()
		} else if !r.flushArmed {
			r.flushArmed = true
			r.clk.At(r.lastFlush+FlushEvery, func() {
				r.flushArmed = false
				if r.alive {
					r.flush()
				}
			})
		}
	})
}

// FlushEvery is the group-commit window in simulated seconds. Placement never
// waits for it; only worker acknowledgements do.
const FlushEvery Time = 15

// flush group-commits the ledger, then releases acknowledgements that were
// waiting for durability. An ack never leaves before the entries it covers
// are in the database or in the local spool.
func (r *Region) flush() {
	r.lastFlush = r.now()
	r.led.Flush()
	acks := r.acks
	r.acks = nil
	for _, f := range acks {
		f()
	}
}

// afterFlush runs f once everything posted so far is durable.
func (r *Region) afterFlush(f func()) {
	r.acks = append(r.acks, f)
	r.markDirty()
}

// ---------------------------------------------------------------------------
// Credits: reserve / release / settle. This is the join the assignment is about.
// ---------------------------------------------------------------------------

func (r *Region) holdFor(est int32, typ ResType) int64 {
	m := float64(est) * r.pol.HoldFactor
	minutes := int64(m)
	if float64(minutes) < m {
		minutes++
	}
	if minutes < 1 {
		minutes = 1
	}
	return minutes * Rate[typ]
}

// ensureCredits makes the project's lease in THIS region at least need, by
// borrowing from the org pool here and then, if the link is up, pulling from
// the other region. It never creates credits and never goes below the lease cap.
func (r *Region) ensureCredits(p *Project, need int64) bool {
	have := r.bal(lease(p.Node, r.ID))
	if have >= need {
		return true
	}
	// Feasibility first: move nothing unless the credits exist where we can
	// reach them (this region's project lease and org pool, plus the peer's if
	// the link is up). A request that cannot succeed must not shuffle credits.
	reach := have + max64(r.bal(lease(p.Tenant.Node, r.ID)), 0)
	if r.w.Link.Up() && r.w.Regions[1-r.ID].alive {
		peer := r.w.Regions[1-r.ID]
		reach += max64(peer.bal(lease(p.Node, peer.ID)), 0) + max64(peer.bal(lease(p.Tenant.Node, peer.ID)), 0)
	}
	if reach < need {
		return false
	}
	short := need - have
	pool := r.bal(lease(p.Tenant.Node, r.ID))
	if pool > 0 {
		take := min64(pool, short)
		r.led.Post(int64(r.now()), ledger.Borrow, 0, 0, p.Tenant.ID, 0,
			ledger.Leg{A: lease(p.Tenant.Node, r.ID), Amt: -take}, ledger.Leg{A: lease(p.Node, r.ID), Amt: take})
		short -= take
	}
	if short <= 0 {
		return true
	}
	if r.w.Link.Up() && r.w.Regions[1-r.ID].alive {
		r.pull(p.Node, p.Tenant, short)
		have = r.bal(lease(p.Node, r.ID))
		if have >= need {
			return true
		}
		short = need - have
		// the other region may hold the org pool credits
		r.pull(p.Tenant.Node, p.Tenant, short)
		pool = r.bal(lease(p.Tenant.Node, r.ID))
		if pool > 0 {
			take := min64(pool, short)
			r.led.Post(int64(r.now()), ledger.Borrow, 0, 0, p.Tenant.ID, 0,
				ledger.Leg{A: lease(p.Tenant.Node, r.ID), Amt: -take}, ledger.Leg{A: lease(p.Node, r.ID), Amt: take})
		}
	}
	return r.bal(lease(p.Node, r.ID)) >= need
}

// pull moves credits for one budget node from the other region into this one.
// It takes the shortfall, or half the other region's surplus if that is more,
// so the next request is likely local. The other region keeps what it holds
// in holds; only its free lease moves.
func (r *Region) pull(node int32, t *Tenant, short int64) {
	peer := r.w.Regions[1-r.ID]
	avail := peer.bal(lease(node, peer.ID))
	if avail <= 0 {
		return
	}
	take := max64(short, avail/2)
	if take > avail {
		take = avail
	}
	transfer(peer, r, node, t.ID, take)
	r.Stats.Pulls++
	r.Stats.PullCredits += take
}

// transfer moves credits between two regions' leases via the in-flight
// account. Each region writes its own half. The sender's half is made durable
// BEFORE the receiver posts its half, so a crash between the two can strand
// credits in the in-flight account (visible to the audit) but can never
// create them in both regions.
func transfer(from, to *Region, node int32, tenant int32, amt int64) {
	t := int64(from.now())
	from.led.Post(t, ledger.XferOut, 0, 0, tenant, 0,
		ledger.Leg{A: lease(node, from.ID), Amt: -amt}, ledger.Leg{A: xfer(node), Amt: amt})
	from.led.Flush()
	to.led.Post(t, ledger.XferIn, 0, 0, tenant, 0,
		ledger.Leg{A: xfer(node), Amt: -amt}, ledger.Leg{A: lease(node, to.ID), Amt: amt})
	from.markDirty()
	to.markDirty()
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ---------------------------------------------------------------------------
// Admit
// ---------------------------------------------------------------------------

// Submit is the admit stage: decide whether the tenant can afford the run and
// whether it goes ahead now, waits, or is refused.
func (r *Region) Submit(a Arrival) (Refusal, bool) {
	if !r.alive {
		return RefRegionDown, false
	}
	if r.seen[a.ID] {
		return Accepted, false // idempotent retry
	}
	r.Stats.Submitted++
	t := r.dir.ByID[a.Tenant]
	p := r.dir.ByNode[a.Proj]
	if r.dir.Capacity[r.ID][a.Type] == 0 {
		r.Stats.Refused[RefNoCapacity]++
		return RefNoCapacity, false
	}
	ts := r.ts[t.ID]
	if ts.blen()+ts.inHeap+ts.running >= r.pol.MaxBacklogPerLimit*Plans[t.Plan].Conc {
		r.Stats.Refused[RefBacklog]++
		return RefBacklog, false
	}
	h := r.holdFor(a.EstMin, a.Type)
	if !r.ensureCredits(p, h) {
		if r.bal(lease(p.Node, r.ID)) < 0 {
			r.Stats.Refused[RefDebt]++
			r.markDirty()
			return RefDebt, false
		}
		r.Stats.Refused[RefCredits]++
		r.markDirty()
		return RefCredits, false
	}
	r.seen[a.ID] = true
	now := int64(r.now())
	r.led.Post(now, ledger.Reserve, a.ID, 0, t.ID, 0,
		ledger.Leg{A: lease(p.Node, r.ID), Amt: -h}, ledger.Leg{A: hold(p.Node, r.ID), Amt: h})
	run := &Run{ID: a.ID, T: t, P: p, Type: a.Type, EstMin: a.EstMin, Arrive: r.now(), State: ledger.RQueued, Hold: h, region: r, runIdx: -1}
	r.runs[run.ID] = run
	r.Stats.Admitted++
	ts.admits++
	r.w.TS[t.ID].Admitted++
	ts.backlog = append(ts.backlog, run)
	r.led.RunEvent(ledger.RunEvent{Run: run.ID, T: int32(now), State: ledger.RQueued, Tenant: t.ID, Node: p.Node, Typ: int8(a.Type), Est: a.EstMin, Hold: h})
	r.releaseTenant(ts)
	r.markDirty()
	return Accepted, true
}

// refuse ends a run without charge and returns its hold (R4 and failures).
func (r *Region) refuse(run *Run, why Refusal) {
	now := int64(r.now())
	r.led.Post(now, ledger.Forfeit, run.ID, run.Attempt, run.T.ID, 0,
		ledger.Leg{A: hold(run.P.Node, r.ID), Amt: -run.Hold}, ledger.Leg{A: lease(run.P.Node, r.ID), Amt: run.Hold})
	run.Hold = 0
	state := ledger.RRefused
	if why == RefFailedAttempts {
		state = ledger.RFailed
		r.Stats.Failed++
	} else {
		r.Stats.Refused[why]++
		r.w.TS[run.T.ID].Refused++
	}
	run.State = state
	run.hgen++
	run.tlGen++
	r.led.RunEvent(ledger.RunEvent{Run: run.ID, T: int32(now), State: state, Attempt: int16(run.Attempt), Tenant: run.T.ID, Node: run.P.Node, Note: int32(why), Typ: int8(run.Type)})
	delete(r.runs, run.ID)
	r.w.Farm.Forget(run.ID)
	r.markDirty()
}

// worstCase is the most a run can cost while it is allowed to run: its own
// estimate times the overrun tolerance. Beyond that the run is stopped.
func (r *Region) worstCase(run *Run) int64 {
	m := r.pol.OverrunCap * float64(run.EstMin)
	minutes := int64(m)
	if float64(minutes) < m {
		minutes++
	}
	return minutes * Rate[run.Type]
}

// topUpForStart raises the run's hold to its worst case before it is placed,
// so a running test never needs credits it does not already hold (R2 and R1
// both stand inside the 3x tolerance). If the credits are not there the run
// waits in the queue; it is never started on credit it cannot cover.
func (r *Region) topUpForStart(run *Run) bool {
	if !r.pol.FixOverrunCap {
		return true
	}
	need := r.worstCase(run) - run.Hold
	if need <= 0 {
		return true
	}
	if run.retryAt > r.now() {
		return false
	}
	if !r.ensureCredits(run.P, need) {
		run.creditWait = true
		run.retryAt = r.now() + 30
		return false
	}
	run.creditWait = false
	r.led.Post(int64(r.now()), ledger.Reserve, run.ID, run.Attempt+1, run.T.ID, 0,
		ledger.Leg{A: lease(run.P.Node, r.ID), Amt: -need}, ledger.Leg{A: hold(run.P.Node, r.ID), Amt: need})
	run.Hold += need
	return true
}

// ---------------------------------------------------------------------------
// Run and meter
// ---------------------------------------------------------------------------

// start places run on slot and tells a worker to execute it.
func (r *Region) start(run *Run, s *Slot, b *Booking) {
	now := r.now()
	ts := r.ts[run.T.ID]
	r.dequeued(run)
	if ts.inHeap > 0 {
		ts.inHeap--
	}
	ts.running++
	if n := ts.running + r.w.Regions[1-r.ID].ts[run.T.ID].running; n > r.w.TS[run.T.ID].MaxRunning {
		r.w.TS[run.T.ID].MaxRunning = n
	}
	run.hgen++
	run.Attempt++
	run.Epoch = r.epoch
	run.Slot = s
	s.Run = run
	r.busy[s.Type]++
	s.ExpEnd = now + Time(r.pol.Guard*float64(run.EstMin)*60)
	run.StartedAt = now
	run.LastHB = now
	run.HBSeen = now
	run.State = ledger.RRunning
	run.Booked = b
	run.runIdx = len(r.running)
	r.running = append(r.running, run)
	w := now - run.EligibleAt
	r.Stats.Started++
	r.Stats.WaitN++
	r.Stats.WaitSum += w
	if w > r.Stats.WaitMax {
		r.Stats.WaitMax = w
	}
	if tw := now - run.Arrive; tw > r.Stats.TenantWaitMax {
		r.Stats.TenantWaitMax = tw
	}
	r.led.RunEvent(ledger.RunEvent{Run: run.ID, T: int32(now), State: ledger.RRunning, Attempt: int16(run.Attempt), Tenant: run.T.ID, Node: run.P.Node,
		Slot: int32(s.Idx), Typ: int8(run.Type), Est: run.EstMin, Hold: run.Hold, Epoch: run.Epoch})
	r.w.Farm.Start(r, run, r.stopLimit(run))
}

// stopLimit is how long an attempt may run before it is stopped (OverrunCap x
// its estimate); 0 when the cap is off. The hold is topped up to cover exactly
// this, so no settlement may bill beyond it.
func (r *Region) stopLimit(run *Run) Time {
	if !r.pol.FixOverrunCap || r.pol.OverrunCap <= 0 {
		return 0
	}
	return Time(r.pol.OverrunCap * float64(run.EstMin) * 60)
}

func (r *Region) removeRunning(run *Run) {
	i := run.runIdx
	if i < 0 {
		return
	}
	last := r.running[len(r.running)-1]
	r.running[i] = last
	last.runIdx = i
	r.running = r.running[:len(r.running)-1]
	run.runIdx = -1
}

func (r *Region) freeSlot(run *Run) {
	s := run.Slot
	if s == nil {
		return
	}
	s.Run = nil
	run.Slot = nil
	r.busy[s.Type]--
	if s.Booking != nil {
		s.Booking.freeSlots = append(s.Booking.freeSlots, s)
	} else {
		r.free[s.Type] = append(r.free[s.Type], s)
	}
}

// OnHeartbeat is a worker's proof of life. Fenced by incarnation and attempt.
func (r *Region) OnHeartbeat(runID int64, fence Fence) {
	if run := r.runs[runID]; run != nil && run.State == ledger.RRunning && run.fence() == fence {
		run.LastHB = r.now()
	}
}

// OnComplete is a worker's completion report. The region validates the fence
// (stale attempt, including one started by an earlier incarnation of this
// region), the state (duplicate) and the claimed end time against its own
// clock; it never trusts the worker's duration.
func (r *Region) OnComplete(runID int64, fence Fence, endedAt Time, timedOut bool) {
	run := r.runs[runID]
	if run == nil {
		r.Stats.Dup++ // already settled and forgotten: a repeat report
		return
	}
	if run.State != ledger.RRunning || run.fence() != fence {
		r.Stats.Stale++ // zombie: reported after being presumed dead
		return
	}
	now := r.now()
	// The region owns the clock. A worker's claimed end is capped at now (it
	// cannot bill more than elapsed time) and at the attempt's stop limit (the
	// region stops every run there, and the hold covers exactly that much), and
	// floored at the last heartbeat this region saw (it cannot under-report
	// below proof of life). The limit cap matters for a worker that died and
	// reports much later claiming it finished then: after a region restart its
	// attempt is still live, so the fence alone does not stop that claim.
	if endedAt > now {
		endedAt = now
	}
	if lim := r.stopLimit(run); lim > 0 && endedAt > run.StartedAt+lim {
		endedAt = run.StartedAt + lim
	}
	if endedAt < run.HBSeen {
		endedAt = run.HBSeen
	}
	if endedAt < run.StartedAt {
		endedAt = run.StartedAt
	}
	r.settle(run, endedAt, timedOut)
}

// billableSeconds returns the seconds of [start,end) not covered by the
// run's booking window (those minutes were paid for with the booking).
func billableSeconds(run *Run, end Time) (sec, free Time) {
	sec = end - run.StartedAt
	if run.Booked == nil {
		return sec, 0
	}
	lo, hi := run.StartedAt, end
	if run.Booked.Start > lo {
		lo = run.Booked.Start
	}
	if run.Booked.End < hi {
		hi = run.Booked.End
	}
	if hi > lo {
		free = hi - lo
	}
	return sec - free, free
}

func ceilMin(sec Time) int64 { return int64((sec + 59) / 60) }

// settle charges the actual minutes at the type's rate (a partial minute
// rounds up, per run), releases the rest of the hold, and leaves a ledger.
func (r *Region) settle(run *Run, endedAt Time, timedOut bool) {
	now := int64(r.now())
	billSec, freeSec := billableSeconds(run, endedAt)
	minutes := ceilMin(billSec)
	if run.Booked == nil && minutes < 1 {
		minutes = 1
	}
	rate := Rate[run.Type]
	charge := minutes * rate
	remaining := run.Hold
	legs := []ledger.Leg{
		{A: hold(run.P.Node, r.ID), Amt: -remaining, Why: ledger.Charge},
		{A: revenue(run.P.Node), Amt: charge, Why: ledger.Charge},
	}
	if rel := remaining - charge; rel != 0 {
		legs = append(legs, ledger.Leg{A: lease(run.P.Node, r.ID), Amt: rel, Why: ledger.Release})
	}
	r.led.Post(now, ledger.Charge, run.ID, run.Attempt, run.T.ID, int(minutes), legs...)
	if over := charge - remaining; over > 0 {
		// R1 bends here by exactly the overrun, which the cap bounds.
		if over > r.Stats.OverrunDebtMax {
			r.Stats.OverrunDebtMax = over
		}
	}
	run.Hold = 0
	r.Stats.BilledMin += minutes
	r.Stats.BookedMin += int64(freeSec) / 60
	st := &r.w.TS[run.T.ID]
	st.Done++
	st.BilledMin += minutes
	st.RanSec += int64(endedAt - run.StartedAt)
	if timedOut {
		r.Stats.TimedOut++
		st.TimedOut++
	}
	r.Stats.Done++
	run.State = ledger.RDone
	note := int32(minutes)
	r.led.RunEvent(ledger.RunEvent{Run: run.ID, T: int32(now), State: ledger.RDone, Attempt: int16(run.Attempt), Tenant: run.T.ID, Node: run.P.Node, Note: note, Typ: int8(run.Type)})
	r.endAttempt(run, true)
	delete(r.runs, run.ID)
	r.w.Farm.Forget(run.ID)
}

// endAttempt frees the slot and tenant concurrency after any attempt ends.
func (r *Region) endAttempt(run *Run, release bool) {
	r.removeRunning(run)
	r.freeSlot(run)
	ts := r.ts[run.T.ID]
	if ts.running > 0 {
		ts.running--
	}
	if release {
		r.releaseTenant(ts)
	}
	r.markDirty()
}

// lose handles an attempt that is gone (worker presumed dead, or pre-empted for
// a booking). Platform-caused loss is free (R7) up to the tenant's quota (abuse 2).
func (r *Region) lose(run *Run, state ledger.RunState) {
	now := r.now()
	// A lost attempt is billed only up to the last heartbeat this region itself
	// observed. Not LastHB: after a restart that is the restart time (it only
	// restarts the liveness clock), and billing up to it would charge the
	// tenant for the region's own downtime.
	elapsed, _ := billableSeconds(run, run.HBSeen)
	if state == ledger.RPreempted {
		elapsed, _ = billableSeconds(run, now)
	}
	if elapsed < 0 {
		elapsed = 0
	}
	mins := ceilMin(elapsed)
	ts := r.ts[run.T.ID]
	if state == ledger.RLost {
		r.Stats.Lost++
	} else {
		r.Stats.Preempted++
	}
	free, usedQuota := true, false
	if state == ledger.RLost && r.pol.FixRestartQuota {
		// The quota is split across regions like every other allowance, so a
		// tenant cannot double it by spreading load; each region counts only
		// its own. The floor is split East-heavy (2/1 of 3), the fraction applies
		// to the region's own admissions.
		floor := r.pol.FreeRestartFloor
		share := (floor*2 + 2) / 3
		if r.ID == West {
			share = floor - share
		}
		quota := share + int(r.pol.FreeRestartFrac*float64(ts.admits))
		if ts.freeRes >= quota {
			free = false
		} else {
			ts.freeRes++
			usedQuota = true
		}
	}
	nowS := int64(now)
	if !free && mins > 0 {
		charge := mins * Rate[run.Type]
		if charge > run.Hold {
			charge = run.Hold
		}
		r.led.Post(nowS, ledger.Charge, run.ID, run.Attempt, run.T.ID, int(mins),
			ledger.Leg{A: hold(run.P.Node, r.ID), Amt: -charge, Why: ledger.Charge}, ledger.Leg{A: revenue(run.P.Node), Amt: charge, Why: ledger.Charge})
		run.Hold -= charge
		r.Stats.BilledMin += mins
		r.Stats.BilledLost++
		r.w.TS[run.T.ID].BilledMin += mins
		r.w.TS[run.T.ID].BilledLost++
	} else {
		r.Stats.AbsorbedMin += mins
		r.w.TS[run.T.ID].FreeMin += mins
	}
	r.w.TS[run.T.ID].LostAttempts++
	r.led.RunEvent(ledger.RunEvent{Run: run.ID, T: int32(nowS), State: state, Attempt: int16(run.Attempt), Tenant: run.T.ID, Node: run.P.Node, Note: int32(mins), Typ: int8(run.Type), Free: usedQuota})
	r.endAttempt(run, false)
	if run.Attempt >= r.pol.MaxAttempts {
		r.refuseFailed(run)
		r.releaseTenant(ts)
		return
	}
	// restart: back to the front of the line, no further charge
	r.Stats.Restarts++
	run.State = ledger.RQueued
	run.Urgent = true
	run.freeRest = true
	ts.inHeap++
	r.enqueueEligible(run)
	r.releaseTenant(ts)
	r.led.RunEvent(ledger.RunEvent{Run: run.ID, T: int32(nowS), State: ledger.RQueued, Attempt: int16(run.Attempt), Tenant: run.T.ID, Node: run.P.Node, Typ: int8(run.Type), Est: run.EstMin, Hold: run.Hold})
	r.markDirty()
}

func (r *Region) refuseFailed(run *Run) {
	// the hold may have shrunk if lost attempts were billed
	r.refuse(run, RefFailedAttempts)
}

// ---------------------------------------------------------------------------
// Concurrency allowance (the tenant's limit, split across regions as a lease)
// ---------------------------------------------------------------------------

func (r *Region) concLimit(t *Tenant) int {
	if !r.pol.FixConcSplit {
		return Plans[t.Plan].Conc
	}
	return int(r.bal(conc(t.Node, r.ID)))
}

// releaseTenant moves backlog runs into the scheduler up to the tenant's headroom.
func (r *Region) releaseTenant(ts *tstate) {
	limit := r.concLimit(ts.T)
	for ts.blen() > 0 && ts.inHeap+ts.running < limit {
		run := ts.backlog[ts.bhead]
		ts.backlog[ts.bhead] = nil
		ts.bhead++
		if ts.bhead > 1024 && ts.bhead*2 > len(ts.backlog) {
			ts.backlog = append([]*Run(nil), ts.backlog[ts.bhead:]...)
			ts.bhead = 0
		}
		ts.inHeap++
		r.enqueueEligible(run)
	}
}

// rebalanceConc pulls spare concurrency allowance from the other region for
// tenants that are blocked on their own limit. Only while the link is up.
func (r *Region) rebalanceConc() {
	if !r.pol.FixConcSplit || !r.w.Link.Up() {
		return
	}
	peer := r.w.Regions[1-r.ID]
	if !peer.alive {
		return
	}
	for _, ts := range r.ts {
		if ts == nil || ts.blen() == 0 {
			continue
		}
		limit := int(r.bal(conc(ts.T.Node, r.ID)))
		if ts.inHeap+ts.running < limit {
			continue
		}
		pts := peer.ts[ts.T.ID]
		pl := int(peer.bal(conc(ts.T.Node, peer.ID)))
		spare := pl - pts.running - pts.inHeap - pts.blen()
		if spare <= 0 {
			continue
		}
		take := min(spare, ts.blen())
		now := int64(r.now())
		peer.led.Post(now, ledger.ConcGrant, 0, 0, ts.T.ID, take,
			ledger.Leg{A: conc(ts.T.Node, peer.ID), Amt: -int64(take)}, ledger.Leg{A: concXfer(ts.T.Node), Amt: int64(take)})
		peer.led.Flush() // sender's half durable first, as for credits
		r.led.Post(now, ledger.ConcGrant, 0, 0, ts.T.ID, take,
			ledger.Leg{A: concXfer(ts.T.Node), Amt: -int64(take)}, ledger.Leg{A: conc(ts.T.Node, r.ID), Amt: int64(take)})
		r.releaseTenant(ts)
	}
}

// ---------------------------------------------------------------------------
// Tick: once a simulated minute
// ---------------------------------------------------------------------------

func (r *Region) tick() {
	if !r.alive {
		return
	}
	now := r.now()
	// 1. heartbeats from live workers
	for _, run := range r.running {
		if r.w.Farm.Beat(run) {
			run.LastHB = now
			run.HBSeen = now
		}
	}
	// 2. liveness: no heartbeat for DeadAfter means presumed lost
	var dead []*Run
	for _, run := range r.running {
		if now-run.LastHB >= r.pol.DeadAfter {
			dead = append(dead, run)
		}
	}
	for _, run := range dead {
		r.logf("run %d on %s/%d presumed lost (no heartbeat %ds)", run.ID, run.Type, run.Slot.Idx, now-run.LastHB)
		r.lose(run, ledger.RLost)
	}
	// 3. aging and refusal
	r.ageQueue()
	// 4. concurrency leases
	r.rebalanceConc()
	r.pump()
	r.flush()
}

// SlotsBusy reports busy/total for a type.
func (r *Region) SlotsBusy(t ResType) (busy, total int) { return r.busy[t], len(r.slots[t]) }

// Load is queued+running work per slot of a type, for the routing front door.
func (r *Region) Load(t ResType) float64 {
	n := len(r.slots[t])
	if n == 0 {
		return 1e9
	}
	q := 0
	for c := 0; c < 4; c++ {
		q += r.heaps[t][c].live
	}
	busy, _ := r.SlotsBusy(t)
	return float64(q+busy) / float64(n)
}
