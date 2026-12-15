package grid

import (
	"context"
	"testing"

	"rungrid/internal/ledger"
	"rungrid/internal/simclock"
)

// newTestWorld builds a memory-only world (no database) with the given policy.
func newTestWorld(t *testing.T, pol Policy, f Faults) *World {
	t.Helper()
	return NewWorld(context.Background(), Config{Seed: 7, Scale: 1, Policy: pol, Faults: f}, [2]*ledger.Writer{})
}

func noFaults() Faults { return Faults{StallMax: 1} }

func tenantOf(w *World, p Plan, i int) *Tenant {
	n := 0
	for _, t := range w.Dir.Tenants {
		if t.Plan == p {
			if n == i {
				return t
			}
			n++
		}
	}
	return nil
}

// globalSum is the sum of every credit account in both ledgers; it must be 0.
func globalSum(w *World) (sum int64) {
	for _, r := range w.Regions {
		for a, v := range r.led.Snapshot() {
			if isCredit(a.Kind) {
				sum += v
			}
		}
	}
	return
}

func TestBilling(t *testing.T) {
	tests := []struct {
		name        string
		typ         ResType
		estMin      int32
		durSec      int32
		wantMin     int64
		wantCredit  int64
		wantTimeout bool
	}{
		{"partial minute rounds up", Linux, 5, 61, 2, 2, false},
		{"exact minutes are not rounded", Linux, 5, 120, 2, 2, false},
		{"one second is one minute", Linux, 5, 1, 1, 1, false},
		{"rate applies per type", Mobile, 5, 180, 3, 30, false},
		{"overrun inside 3x tolerance is billed in full", Windows, 2, 330, 6, 12, false},
		{"beyond 3x the run is stopped and billed 3x", Windows, 2, 900, 6, 12, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			tn := tenantOf(w, Team, 0)
			a := Arrival{ID: 1, T: 0, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: tc.typ, EstMin: tc.estMin, DurSec: tc.durSec}
			w.Feed([]Arrival{a})
			w.Clock.RunUntil(3 * simclock.Hour)
			var minutes, credits int64
			for _, r := range w.Regions {
				minutes += r.led.Units
				credits += r.bal(revenue(tn.Projects[0].Node))
			}
			if minutes != tc.wantMin || credits != tc.wantCredit {
				t.Fatalf("minutes=%d credits=%d, want %d and %d", minutes, credits, tc.wantMin, tc.wantCredit)
			}
			if got := w.TS[tn.ID].TimedOut == 1; got != tc.wantTimeout {
				t.Fatalf("timed out = %v, want %v", got, tc.wantTimeout)
			}
			if s := globalSum(w); s != 0 {
				t.Fatalf("credits not conserved: %d", s)
			}
			for _, r := range w.Regions {
				for a, v := range r.led.Snapshot() {
					if a.Kind == ledger.Hold && v != 0 {
						t.Fatalf("hold left open: %+v = %d", a, v)
					}
				}
			}
		})
	}
}

func TestAdmission(t *testing.T) {
	tests := []struct {
		name string
		plan Plan
		typ  ResType
		est  int32
		want Refusal
	}{
		{"affordable run is accepted", Team, Linux, 10, Accepted},
		{"free tenant cannot afford 100 minutes of mobile", Free, Mobile, 100, RefCredits},
		{"west has no mobile devices but east does", Team, Mobile, 5, Accepted},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			tn := tenantOf(w, tc.plan, 0)
			a := Arrival{ID: 1, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: tc.typ, EstMin: tc.est, DurSec: 60}
			w.Submit(a)
			got := Accepted
			for i := Refusal(1); i < NRefusal; i++ {
				if w.Outcome[i] > 0 {
					got = i
				}
			}
			if got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

// R1: a tenant can never spend more than it bought, whatever the estimates.
func TestNeverOverspends(t *testing.T) {
	tests := []struct {
		name string
		est  int32
		dur  int32
	}{
		{"estimate 3x too low", 1, 180},
		{"estimate 3x too high", 9, 180},
		{"wildly low estimate is capped", 1, 3600},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			tn := tenantOf(w, Free, 0)
			var arr []Arrival
			for i := 0; i < 200; i++ {
				arr = append(arr, Arrival{ID: int64(i + 1), T: Time(i * 30), Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Windows, EstMin: tc.est, DurSec: tc.dur})
			}
			w.Feed(arr)
			w.Clock.RunUntil(8 * simclock.Hour)
			if over := w.Spent(tn) - w.Bought(tn); over > 0 {
				t.Fatalf("overspent by %d", over)
			}
			if s := globalSum(w); s != 0 {
				t.Fatalf("credits not conserved: %d", s)
			}
		})
	}
}

// R7/R8: lost attempts are free only up to the quota (3 in total, split by region).
func TestLostAttemptsAndQuota(t *testing.T) {
	tests := []struct {
		name             string
		fix              bool
		runs             int
		minFree, maxFree int64
	}{
		{"baseline absorbs every lost attempt", false, 8, 8, 8},
		{"quota absorbs at most three, whichever region the runs land in", true, 8, 1, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pol := DefaultPolicy()
			pol.FixRestartQuota = tc.fix
			w := newTestWorld(t, pol, noFaults())
			w.Start()
			tn := tenantOf(w, Team, 0)
			var arr []Arrival
			for i := 0; i < tc.runs; i++ {
				arr = append(arr, Arrival{ID: int64(i + 1), T: Time(i * 600), Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 10, DurSec: 600, Crashy: true})
			}
			w.Feed(arr)
			w.Clock.RunUntil(6 * simclock.Hour)
			st := w.TS[tn.ID]
			free := st.LostAttempts - st.BilledLost
			if free < tc.minFree || free > tc.maxFree {
				t.Fatalf("free lost attempts = %d, want %d..%d (lost %d, billed %d)", free, tc.minFree, tc.maxFree, st.LostAttempts, st.BilledLost)
			}
			if st.Done != int64(tc.runs) {
				t.Fatalf("every run must still finish: done %d of %d", st.Done, tc.runs)
			}
			if s := globalSum(w); s != 0 {
				t.Fatalf("credits not conserved: %d", s)
			}
		})
	}
}

// R5: a duplicate or stale completion report never bills twice.
func TestDuplicateAndStaleReports(t *testing.T) {
	tests := []struct {
		name  string
		at    Time // when the extra report arrives (the real one lands at 120s)
		extra func(w *World, r *Region, run *Run)
	}{
		{"same report again after settlement", 300, func(w *World, r *Region, run *Run) { r.OnComplete(run.ID, run.fence(), w.Clock.Now(), false) }},
		{"report from an older attempt, mid-run", 60, func(w *World, r *Region, run *Run) {
			r.OnComplete(run.ID, Fence{run.Epoch, run.Attempt - 1}, w.Clock.Now(), false)
		}},
		{"same attempt number from an earlier incarnation", 60, func(w *World, r *Region, run *Run) {
			r.OnComplete(run.ID, Fence{run.Epoch - 1, run.Attempt}, w.Clock.Now(), false)
		}},
		{"report for a run we never heard of", 60, func(w *World, r *Region, run *Run) { r.OnComplete(999, Fence{0, 1}, w.Clock.Now(), false) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			tn := tenantOf(w, Team, 0)
			w.Feed([]Arrival{{ID: 1, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 5, DurSec: 120}})
			w.Clock.RunUntil(30)
			var r *Region
			var run *Run
			for _, rr := range w.Regions {
				if x := rr.runs[1]; x != nil {
					r, run = rr, x
				}
			}
			if run == nil {
				t.Fatal("run not placed")
			}
			fence := *run
			w.Clock.RunUntil(tc.at)
			tc.extra(w, r, &fence)
			w.Clock.RunUntil(900)
			var minutes int64
			for _, rr := range w.Regions {
				minutes += rr.led.Units
			}
			if minutes != 2 {
				t.Fatalf("billed %d minutes, want exactly 2", minutes)
			}
		})
	}
}

// R3: when a slot frees, the higher plan is placed before older lower-plan runs.
func TestHigherPlanPlacedFirst(t *testing.T) {
	w := newTestWorld(t, DefaultPolicy(), noFaults())
	w.Start()
	ent := tenantOf(w, Enterprise, 0)
	var arr []Arrival
	for i := 0; i < 8; i++ { // 8 distinct free tenants: 4 start on the 4 devices, 4 queue
		ft := tenantOf(w, Free, i)
		arr = append(arr, Arrival{ID: int64(i + 1), T: 0, Tenant: ft.ID, Proj: ft.Projects[0].Node, Type: Mobile, EstMin: 4, DurSec: 240})
	}
	arr = append(arr, Arrival{ID: 100, T: 30, Tenant: ent.ID, Proj: ent.Projects[0].Node, Type: Mobile, EstMin: 4, DurSec: 240})
	w.Feed(arr)
	w.Clock.RunUntil(4*60 + 20) // the first four finished at 240s; their slots have been re-filled
	run := w.Regions[East].runs[100]
	if run == nil || run.State != ledger.RRunning {
		t.Fatalf("enterprise run should have taken a freed device ahead of the older Free runs: %+v", run)
	}
}

// R4: a run that cannot be placed in 10 minutes is refused, uncharged, never left waiting.
func TestMaxWaitRefusesUncharged(t *testing.T) {
	w := newTestWorld(t, DefaultPolicy(), noFaults())
	w.Start()
	var arr []Arrival
	for i := 0; i < 10; i++ { // 10 runs of 18 min on 4 devices
		ft := tenantOf(w, Free, i)
		arr = append(arr, Arrival{ID: int64(i + 1), T: 0, Tenant: ft.ID, Proj: ft.Projects[0].Node, Type: Mobile, EstMin: 6, DurSec: 1080})
	}
	w.Feed(arr)
	w.Clock.RunUntil(5 * simclock.Hour)
	e := w.Regions[East]
	if e.Stats.WaitMax > w.Cfg.Policy.MaxWaitSec {
		t.Fatalf("a run waited %ds, over the %ds promise", e.Stats.WaitMax, w.Cfg.Policy.MaxWaitSec)
	}
	if got := e.Stats.Refused[RefWaitTooLong]; got != 6 {
		t.Fatalf("refused for waiting too long = %d, want 6", got)
	}
	for i := 0; i < 10; i++ {
		ft := tenantOf(w, Free, i)
		st := w.TS[ft.ID]
		if st.Refused == 1 && w.Spent(ft) != 0 {
			t.Fatalf("a refused run was charged %d", w.Spent(ft))
		}
	}
	if s := globalSum(w); s != 0 {
		t.Fatalf("credits not conserved: %d", s)
	}
}

// A Free tenant cannot start a run it could not pay for at 3x its estimate.
func TestStartNeedsWorstCaseCredits(t *testing.T) {
	w := newTestWorld(t, DefaultPolicy(), noFaults())
	w.Start()
	ft := tenantOf(w, Free, 0) // 500 credits; 20 min of mobile at 3x = 600
	w.Feed([]Arrival{{ID: 1, Tenant: ft.ID, Proj: ft.Projects[0].Node, Type: Mobile, EstMin: 20, DurSec: 1200}})
	w.Clock.RunUntil(2 * simclock.Hour)
	var refused int64
	for _, r := range w.Regions {
		refused += r.Stats.Refused[RefStartCredits]
	}
	if refused != 1 || w.Spent(ft) != 0 {
		t.Fatalf("want 1 refusal for start credits and no charge: refused %d spent %d", refused, w.Spent(ft))
	}
}

// R9: booked slots are free the moment the window starts, even if runs overrun into it.
// Collision: if the booking then holds every slot of that type for longer than
// the 10-minute promise, pre-empted runs are refused uncharged rather than restarted.
func TestBookingPreemptsOverrun(t *testing.T) {
	w := newTestWorld(t, DefaultPolicy(), noFaults())
	w.Start()
	ent := tenantOf(w, Enterprise, 0)
	e := w.Regions[East]
	for i := 0; i < 6; i++ { // submitted straight to East so the test is about the booking, not routing
		tt := tenantOf(w, Team, i%5)
		a := Arrival{ID: int64(i + 1), T: 0, Tenant: tt.ID, Proj: tt.Projects[0].Node, Type: Mac, EstMin: 10, DurSec: 3600}
		w.Farm.Register(a)
		if ref, _ := e.Submit(a); ref != Accepted {
			t.Fatalf("submit: %v", ref)
		}
	}
	start := simclock.HM(0, 20)
	if _, ref := e.CreateBooking(ent, ent.Projects[0], Mac, 6, start, start+simclock.Hour); ref != Accepted {
		t.Fatalf("booking refused: %v", ref)
	}
	w.Clock.RunUntil(start + 1)
	b := w.Bookings[0]
	if b.Short != 0 || len(b.slots) != 6 {
		t.Fatalf("booking short by %d, holds %d of 6", b.Short, len(b.slots))
	}
	if e.Stats.Preempted != 6 {
		t.Fatalf("expected 6 pre-emptions, got %d", e.Stats.Preempted)
	}
	w.Clock.RunUntil(8 * simclock.Hour)
	var billed int64
	for _, tn := range w.Dir.Tenants {
		if tn.Plan == Team {
			billed += w.Spent(tn)
		}
	}
	if billed != 0 {
		t.Fatalf("pre-empted runs that never completed must be free, charged %d", billed)
	}
	if got := w.Spent(ent); got != 6*60*Rate[Mac] {
		t.Fatalf("booker is charged for the whole window: %d", got)
	}
	if s := globalSum(w); s != 0 {
		t.Fatalf("credits not conserved: %d", s)
	}
}

// R10 + R1: during a partition each region spends only its own lease.
func TestPartitionHardLeaseCap(t *testing.T) {
	w := newTestWorld(t, DefaultPolicy(), noFaults())
	w.Start()
	tn := tenantOf(w, Free, 0) // 500 credits: East lease ~325, West ~175
	w.Partition(true)
	var arr []Arrival
	for i := 0; i < 100; i++ {
		arr = append(arr, Arrival{ID: int64(i + 1), T: Time(i * 120), Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Windows, EstMin: 10, DurSec: 600})
	}
	w.Feed(arr)
	w.Clock.RunUntil(10 * simclock.Hour)
	if over := w.Spent(tn) - w.Bought(tn); over > 0 {
		t.Fatalf("overspent by %d while partitioned", over)
	}
	if w.Link.Cuts != 1 || w.Regions[0].Stats.Pulls+w.Regions[1].Stats.Pulls != 0 {
		t.Fatalf("no credits may move between regions while the link is cut")
	}
}

// The simulated workers' faults are a pure function of (seed, run, attempt).
func TestFencing(t *testing.T) {
	tests := []struct {
		name string
		a, b int64
		eq   bool
	}{
		{"same inputs repeat", 1, 1, true},
		{"different runs differ", 1, 2, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if (rnd(5, tc.a, 1, 1) == rnd(5, tc.b, 1, 1)) != tc.eq {
				t.Fatal("rnd not a pure function of its inputs")
			}
		})
	}
}

// A worker's claimed end is capped at now and floored at the last heartbeat the
// region saw, so it can neither over- nor under-bill.
func TestWorkerClaimIsBounded(t *testing.T) {
	tests := []struct {
		name    string
		claim   Time
		at      Time
		wantMin int64
	}{
		{"claim before proof of life is floored to the last heartbeat", 20, 185, 3},
		{"claim in the future is capped at now", 9999, 185, 4},
		{"honest claim", 185, 185, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			tn := tenantOf(w, Team, 0)
			w.Feed([]Arrival{{ID: 1, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 10, DurSec: 3000}})
			w.Clock.RunUntil(tc.at)
			var r *Region
			var run *Run
			for _, rr := range w.Regions {
				if x := rr.runs[1]; x != nil {
					r, run = rr, x
				}
			}
			if run == nil {
				t.Fatal("run not placed")
			}
			r.OnComplete(1, run.fence(), tc.claim, false)
			var minutes int64
			for _, rr := range w.Regions {
				minutes += rr.led.Units
			}
			if minutes != tc.wantMin {
				t.Fatalf("billed %d minutes, want %d", minutes, tc.wantMin)
			}
		})
	}
}

// A finished worker does not heartbeat, even if its report has not been delivered
// (the region was down): otherwise the heartbeat floor on billing would charge
// the tenant for the delay.
func TestFinishedWorkerDoesNotHeartbeat(t *testing.T) {
	tests := []struct {
		name     string
		endsAt   Time // the attempt's real end, relative to now=30s
		wantBeat bool
	}{
		{"still working", 500, true},
		{"already finished, report undelivered", 20, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			tn := tenantOf(w, Team, 0)
			w.Feed([]Arrival{{ID: 1, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 10, DurSec: 400}})
			w.Clock.RunUntil(30)
			var run *Run
			for _, rr := range w.Regions {
				if x := rr.runs[1]; x != nil {
					run = x
				}
			}
			if run == nil {
				t.Fatal("run not placed")
			}
			w.Farm.attempts[1].end = tc.endsAt
			if got := w.Farm.Beat(run); got != tc.wantBeat {
				t.Fatalf("Beat = %v, want %v", got, tc.wantBeat)
			}
		})
	}
}

// durable is what a crash of region r right now would leave in its database:
// the cached balance minus everything still in the outbox.
func durable(r *Region, a ledger.Acct) int64 {
	v := r.led.Bal(a)
	for _, e := range r.led.Unflushed() {
		if e.Acct == a {
			v -= e.Amount
		}
	}
	return v
}

// A cross-region credit transfer is two postings, one in each ledger, through
// the in-flight account. The sender's half must be durable before the
// receiver's half is posted. Otherwise, if the receiver's database gets its
// half first and the sender then crashes, the receiver holds credits the
// sender never gave up: credits exist in both leases and the in-flight account
// goes negative. The assertions are on the durable view, i.e. what recovery
// would rebuild from the databases.
func TestTransferSenderDurableFirst(t *testing.T) {
	const amt = 50
	tests := []struct {
		name         string
		from, to     int8
		flushToFirst bool // the receiver's group commit fires before anything else
		wantInFlight int64
		wantLeases   int64 // change in the two durable leases together
	}{
		{"east to west, receiver not yet flushed", East, West, false, amt, -amt},
		{"west to east, receiver not yet flushed", West, East, false, amt, -amt},
		{"east to west, receiver flushes first", East, West, true, 0, 0},
		{"west to east, receiver flushes first", West, East, true, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			node := tenantOf(w, Team, 0).Projects[0].Node
			from, to := w.Regions[tc.from], w.Regions[tc.to]
			leases := func() int64 {
				return durable(from, lease(node, from.ID)) + durable(to, lease(node, to.ID))
			}
			inFlight := func() int64 {
				return durable(from, xfer(node)) + durable(to, xfer(node))
			}
			if from.bal(lease(node, from.ID)) < amt {
				t.Fatalf("setup: sender lease %d below %d", from.bal(lease(node, from.ID)), amt)
			}
			before := leases()

			transfer(from, to, node, 0, amt)
			if tc.flushToFirst {
				to.led.Flush()
			}

			if got := inFlight(); got < 0 {
				t.Fatalf("durable in-flight balance %d is negative: credits created", got)
			}
			if got := inFlight(); got != tc.wantInFlight {
				t.Errorf("durable in-flight = %d, want %d", got, tc.wantInFlight)
			}
			if got := leases() - before; got > 0 {
				t.Fatalf("durable leases grew by %d: credits exist in both regions", got)
			} else if got != tc.wantLeases {
				t.Errorf("durable leases changed by %d, want %d", got, tc.wantLeases)
			}
		})
	}
}

// memDB stands in for one region's database in memory-only tests. It keeps
// every batch the region's ledger commits, so a test can crash the region and
// rebuild it from exactly what would have been durable. Attach it straight
// after newTestWorld: the opening grants are already flushed and become its
// starting balances.
type memDB struct {
	base    map[ledger.Acct]int64
	entries []ledger.Entry
	events  []ledger.RunEvent
	epochs  int32
}

func attachMemDB(r *Region) *memDB {
	db := &memDB{base: r.led.Snapshot()}
	r.led.Sink = func(b ledger.Batch) {
		db.entries = append(db.entries, b.Entries...)
		db.events = append(db.events, b.Runs...)
	}
	return db
}

// state is what loadDurable would read: balances, the latest event of every
// live run, arrival times, high-water marks and a new incarnation number.
func (db *memDB) state() durableState {
	ds := durableState{bal: map[ledger.Acct]int64{}, arrive: map[int64]Time{}}
	for a, v := range db.base {
		ds.bal[a] = v
	}
	for _, e := range db.entries {
		ds.bal[e.Acct] += e.Amount
		ds.maxTxn = max(ds.maxTxn, e.Txn&(1<<56-1))
	}
	latest := map[int64]ledger.RunEvent{}
	var order []int64
	for _, e := range db.events {
		if _, ok := latest[e.Run]; !ok {
			order = append(order, e.Run)
			ds.arrive[e.Run] = Time(e.T)
		}
		latest[e.Run] = e
		ds.maxSeq = max(ds.maxSeq, e.Seq)
	}
	for _, id := range order {
		e := latest[id]
		if e.State == ledger.RQueued || e.State == ledger.RRunning || e.State == ledger.RBookingActive {
			ds.live = append(ds.live, evRow{run: e.Run, t: e.T, state: int16(e.State), attempt: e.Attempt, tenant: e.Tenant,
				node: e.Node, typ: int16(e.Typ), est: e.Est, hold: e.Hold, slot: e.Slot, epoch: e.Epoch})
		}
	}
	ds.holds = map[int64]int64{}
	for _, e := range db.entries {
		if e.Acct.Kind == ledger.Hold && e.Ref > 0 {
			ds.holds[e.Ref] += e.Amount
		}
	}
	ds.quota = map[int32]quotaUse{}
	for _, e := range db.events {
		q := ds.quota[e.Tenant]
		if e.State == ledger.RQueued && e.Attempt == 0 && e.Run > 0 {
			q.admits++
		}
		if e.State == ledger.RLost && e.Free {
			q.freeRes++
		}
		ds.quota[e.Tenant] = q
	}
	db.epochs++
	ds.epoch = db.epochs
	return ds
}

// crashAndRecover kills region r now, keeps it down for downFor, then rebuilds
// it from db the way restart does from Postgres.
func crashAndRecover(w *World, r *Region, db *memDB, downFor Time) {
	r.crash()
	w.Clock.RunUntil(w.Clock.Now() + downFor)
	r.led.Flush() // the local spool drains first, as in loadDurable
	r.rebuild(db.state())
}

// submitEast admits one run straight into East at the current time and makes
// the admission durable, so a following crash keeps the run.
func submitEast(w *World, a Arrival) *Region {
	r := w.Regions[East]
	w.Farm.Register(a)
	if ref, _ := r.Submit(a); ref != Accepted {
		panic("setup: run refused: " + ref.String())
	}
	r.led.Flush()
	return r
}

// A run started inside the group-commit window that a crash then loses comes
// back queued with its old attempt number and is started again with the same
// number. The worker of the lost attempt is still running. Its report must not
// settle the new attempt (it would bill only the minutes since the restart and
// end the run while the new worker is still going).
func TestRecoveryFencesAttemptLostInCrash(t *testing.T) {
	tests := []struct {
		name         string
		startDurable bool // the RRunning event was flushed before the crash
		wantStopped  bool // recovery stops the old worker
	}{
		{"start lost in the crash: the old worker is stopped and the run starts again", false, true},
		{"start durable: the surviving worker keeps running and settles", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			db := attachMemDB(w.Regions[East])
			tn := tenantOf(w, Team, 0)
			w.Clock.RunUntil(61) // the minute tick at 60 has just flushed
			r := submitEast(w, Arrival{ID: 1, T: 61, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 10, DurSec: 600})
			w.Clock.RunUntil(62)
			if run := r.runs[1]; run == nil || run.State != ledger.RRunning {
				t.Fatal("setup: run not started")
			}
			old := w.Farm.attempts[1]
			if tc.startDurable {
				r.led.Flush()
			}

			crashAndRecover(w, r, db, 300)
			if old.cancelled != tc.wantStopped {
				t.Errorf("old worker stopped = %v, want %v", old.cancelled, tc.wantStopped)
			}
			w.Clock.RunUntil(2 * simclock.Hour)

			st := w.TS[tn.ID]
			if st.Done != 1 || st.BilledMin != 10 {
				t.Fatalf("done %d, billed %d minutes; want the run settled once for its 10 minutes", st.Done, st.BilledMin)
			}
			if r.Stats.Stale != 0 {
				t.Errorf("%d stale reports; the old worker should have been stopped or matched", r.Stats.Stale)
			}
			if s := globalSum(w); s != 0 {
				t.Fatalf("credits not conserved: %d", s)
			}
			if v := r.bal(hold(tn.Projects[0].Node, East)); v != 0 {
				t.Fatalf("hold left open after recovery: %d", v)
			}
		})
	}
}

// A lost attempt beyond the free quota is billed up to the last heartbeat the
// region itself saw. After a restart the region has seen none (they died with
// it), so the region's downtime and the time to presume the worker lost are
// never billed.
func TestLostAttemptBilledToLastHeartbeatSeen(t *testing.T) {
	tests := []struct {
		name    string
		restart bool
		wantMin int64
	}{
		{"region stays up: billed to the heartbeat at 360s", false, 5},
		{"region restarts after the worker died: nothing provable to bill", true, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pol := DefaultPolicy()
			pol.FreeRestartFloor, pol.FreeRestartFrac = 0, 0 // every lost attempt is billable
			w := newTestWorld(t, pol, noFaults())
			w.Start()
			db := attachMemDB(w.Regions[East])
			tn := tenantOf(w, Team, 0)
			w.Clock.RunUntil(61)
			r := submitEast(w, Arrival{ID: 1, T: 61, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 30, DurSec: 3600})
			w.Clock.RunUntil(62)
			r.led.Flush() // the start is durable

			w.Clock.RunUntil(361) // last heartbeat seen at the 360s tick
			if !w.Farm.KillWorker(r.runs[1].Slot) {
				t.Fatal("setup: no worker to kill")
			}
			if tc.restart {
				w.Clock.RunUntil(400)
				crashAndRecover(w, r, db, 600)
			}
			w.Clock.RunUntil(1500) // presumed lost by now; the restarted attempt is still running

			st := w.TS[tn.ID]
			if st.LostAttempts != 1 {
				t.Fatalf("lost attempts = %d, want 1", st.LostAttempts)
			}
			if st.BilledMin != tc.wantMin {
				t.Fatalf("billed %d minutes for the lost attempt, want %d", st.BilledMin, tc.wantMin)
			}
		})
	}
}

// The hold covers the worst case only if no settlement bills past the run's
// own stop limit (3x its estimate). A worker that died and comes back much
// later (a zombie) claims it finished when it returned. Normally it is fenced:
// the attempt was presumed lost long before. But a region that restarts gives
// its recovered runs a fresh liveness clock, so a zombie reporting soon after
// the restart still matches the attempt. Its claim must be capped at the limit.
func TestSettlementNeverExceedsStopLimit(t *testing.T) {
	tests := []struct {
		name     string
		zombieAt Time // when the dead worker reports, claiming it finished then
		wantMin  int64
	}{
		{"zombie reports long after the limit: billed the limit", 1000, 6},
		{"zombie reports inside the limit: billed what it claims", 300, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			db := attachMemDB(w.Regions[East])
			tn := tenantOf(w, Team, 0)
			w.Clock.RunUntil(61)
			r := submitEast(w, Arrival{ID: 1, T: 61, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 2, DurSec: 600})
			w.Clock.RunUntil(62)
			r.led.Flush() // the start is durable: recovery brings the run back as running

			a := w.Farm.attempts[1]
			a.crashAt = 100 // the worker dies, then comes back as a zombie
			w.Clock.At(tc.zombieAt, func() { w.Farm.deliver(a, tc.zombieAt) })
			w.Clock.RunUntil(110)
			crashAndRecover(w, r, db, tc.zombieAt-110-60) // back up 60s before the zombie reports
			w.Clock.RunUntil(2 * simclock.Hour)

			if got := r.Stats.OverrunDebtMax; got != 0 {
				t.Errorf("a settlement exceeded its hold by %d credits", got)
			}
			if st := w.TS[tn.ID]; st.Done != 1 || st.BilledMin != tc.wantMin {
				t.Fatalf("done %d, billed %d minutes; want 1 run billed %d", st.Done, st.BilledMin, tc.wantMin)
			}
		})
	}
}

// A crash must not hand a tenant a fresh free-restart quota: the region
// rebuilds how many free restarts each tenant has used from its database.
func TestRecoveryKeepsFreeRestartQuota(t *testing.T) {
	tests := []struct {
		name    string
		restart bool // the region restarts between the two lost attempts
	}{
		{"no restart: the second loss is billed", false},
		{"restart between losses: the second loss is still billed", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pol := DefaultPolicy()
			pol.FreeRestartFloor, pol.FreeRestartFrac = 1, 0 // East's share of the quota: one free restart
			w := newTestWorld(t, pol, noFaults())
			w.Start()
			db := attachMemDB(w.Regions[East])
			tn := tenantOf(w, Team, 0)
			crashy := func(id int64, at Time) Arrival {
				return Arrival{ID: id, T: at, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Linux, EstMin: 10, DurSec: 600, Crashy: true}
			}
			w.Clock.RunUntil(61)
			r := submitEast(w, crashy(1, 61))
			w.Clock.RunUntil(1500) // first attempt lost (free), second finished
			if tc.restart {
				crashAndRecover(w, r, db, 60)
			}
			w.Clock.RunUntil(1621)
			submitEast(w, crashy(2, 1621))
			w.Clock.RunUntil(4 * simclock.Hour)

			st := w.TS[tn.ID]
			if st.LostAttempts != 2 || st.BilledLost != 1 {
				t.Fatalf("lost %d attempts, billed %d; want 2 lost and the second billed", st.LostAttempts, st.BilledLost)
			}
		})
	}
}

// A run's hold is raised to 3x its estimate just before placement. If the run
// is then not placed (here a booking takes every slot of its type), no run
// event records the raised hold. Recovery must rebuild the hold from the
// ledger, or it restores the admission hold and strands the rest.
func TestRecoveryRestoresToppedUpHold(t *testing.T) {
	tests := []struct {
		name  string
		crash bool
	}{
		{"no crash", false},
		{"crash after the top-up is durable", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newTestWorld(t, DefaultPolicy(), noFaults())
			w.Start()
			db := attachMemDB(w.Regions[East])
			tn, booker := tenantOf(w, Team, 0), tenantOf(w, Team, 1)
			w.Clock.RunUntil(61)
			r := w.Regions[East]
			if _, ref := r.CreateBooking(booker, booker.Projects[0], Mac, len(r.slots[Mac]), 600, 1200); ref != Accepted {
				t.Fatalf("setup: booking refused: %v", ref)
			}
			submitEast(w, Arrival{ID: 1, T: 61, Tenant: tn.ID, Proj: tn.Projects[0].Node, Type: Mac, EstMin: 10, DurSec: 300})
			w.Clock.RunUntil(62)
			run := r.runs[1]
			if run == nil || run.State != ledger.RQueued || run.Hold != r.worstCase(run) {
				t.Fatal("setup: want the run queued behind the booking with its hold topped up")
			}
			if tc.crash {
				r.led.Flush()
				crashAndRecover(w, r, db, 60)
				if got := r.runs[1].Hold; got != r.worstCase(r.runs[1]) {
					t.Errorf("recovered hold = %d, want the topped-up %d", got, r.worstCase(r.runs[1]))
				}
			}
			w.Clock.RunUntil(3 * simclock.Hour)

			for a, v := range r.led.Snapshot() {
				if a.Kind == ledger.Hold && v != 0 {
					t.Fatalf("hold account %+v left at %d", a, v)
				}
			}
			if s := globalSum(w); s != 0 {
				t.Fatalf("credits not conserved: %d", s)
			}
		})
	}
}
