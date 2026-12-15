package grid

import (
	"context"
	"fmt"

	"rungrid/internal/ledger"
	"rungrid/internal/simclock"
)

// Link is the connection between the two regions. Cutting it stops credit
// and concurrency transfers; it does not stop either region from working.
type Link struct {
	up    bool
	Since Time
	Cuts  int
}

func (l *Link) Up() bool { return l.up }

// World is the whole system under simulation: two regions, the worker farm,
// the link, and the routing front door.
type World struct {
	Clock   *simclock.Clock
	Dir     *Directory
	Cfg     Config
	Regions [2]*Region
	Link    *Link
	Farm    *Farm
	Writers [2]*ledger.Writer

	Bookings    []*Booking
	apiID       int64
	nextBooking int64

	feed    []Arrival
	feedIdx int

	Outcome [NRefusal]int64 // final outcome of each submitted run at the front door
	Total   int64
	Events  []string // chaos / control log, newest last
	ctx     context.Context

	TS            []TenantStat // by tenant id, both regions combined
	MaxConcExcess int
	ConcViolMin   int

	// OnTick, when set, is called after every simulated minute (UI, checks).
	OnTick func(now Time)
}

// NewWorld builds the directory, regions and ledgers and grants initial credits.
// writers may hold nil entries for memory-only runs (unit tests).
func NewWorld(ctx context.Context, cfg Config, writers [2]*ledger.Writer) *World {
	if cfg.EastShare == 0 {
		cfg.EastShare = 0.65
	}
	w := &World{Clock: simclock.New(cfg.Seed), Cfg: cfg, Writers: writers, ctx: ctx}
	w.Dir = BuildDirectory(cfg.Scale)
	w.Link = &Link{up: true}
	w.Farm = newFarm(w)
	for i := int8(0); i < 2; i++ {
		r := newRegion(w, i)
		r.led = ledger.New(i, writers[i])
		w.Regions[i] = r
	}
	w.TS = make([]TenantStat, len(w.Dir.Tenants)+1)
	w.grant()
	return w
}

// grant posts every tenant's purchase and the initial split of credits and of
// the concurrency allowance between regions. East's share is capacity-proportional.
func (w *World) grant() {
	f := w.Cfg.EastShare
	for _, t := range w.Dir.Tenants {
		spec := Plans[t.Plan]
		for _, r := range w.Regions {
			var total int64
			share := func(x int64) int64 {
				e := int64(float64(x)*f + 0.5)
				if r.ID == East {
					return e
				}
				return x - e
			}
			var legs []ledger.Leg
			for _, p := range t.Projects {
				a := share(p.Alloc)
				total += a
				legs = append(legs, ledger.Leg{A: lease(p.Node, r.ID), Amt: a, Why: ledger.Allocate})
			}
			if pool := share(t.Pool); pool > 0 {
				total += pool
				legs = append(legs, ledger.Leg{A: lease(t.Node, r.ID), Amt: pool, Why: ledger.Allocate})
			}
			legs = append(legs, ledger.Leg{A: source(t.Node), Amt: -total, Why: ledger.Purchase})
			r.led.Post(0, ledger.Purchase, 0, 0, t.ID, 0, legs...)
			c := int64(float64(spec.Conc)*f + 0.5)
			if r.ID == West {
				c = int64(spec.Conc) - c
			}
			r.led.Post(0, ledger.ConcGrant, 0, 0, t.ID, int(c),
				ledger.Leg{A: concSrc(t.Node), Amt: -c}, ledger.Leg{A: conc(t.Node, r.ID), Amt: c})
		}
	}
	for _, r := range w.Regions {
		r.led.Flush()
	}
}

// Feed installs the day's arrivals (sorted by time). Arrivals are fed lazily
// so 900,000 runs do not become 900,000 queued events.
func (w *World) Feed(a []Arrival) {
	w.feed = a
	w.feedIdx = 0
	w.scheduleNextArrival()
}

func (w *World) scheduleNextArrival() {
	if w.feedIdx >= len(w.feed) {
		return
	}
	a := w.feed[w.feedIdx]
	w.Clock.At(a.T, func() {
		for w.feedIdx < len(w.feed) && w.feed[w.feedIdx].T <= w.Clock.Now() {
			w.Submit(w.feed[w.feedIdx])
			w.feedIdx++
		}
		w.scheduleNextArrival()
	})
}

// route orders regions for a request: the one with the lighter queue per slot
// first, home region on ties. Only live regions that have slots of the type.
func (w *World) route(a Arrival) []*Region {
	t := w.Dir.ByID[a.Tenant]
	var cand []*Region
	for _, r := range w.Regions {
		if r.alive && w.Dir.Capacity[r.ID][a.Type] > 0 {
			cand = append(cand, r)
		}
	}
	if len(cand) == 2 {
		l0, l1 := cand[0].Load(a.Type), cand[1].Load(a.Type)
		first := t.Home
		if l0+0.05 < l1 {
			first = 0
		} else if l1+0.05 < l0 {
			first = 1
		}
		if cand[0].ID != first {
			cand[0], cand[1] = cand[1], cand[0]
		}
	}
	return cand
}

// Submit is the front door. A refusal for credits in one region is retried in
// the other: the tenant's credits are global, each region spends only what it holds.
func (w *World) Submit(a Arrival) (Refusal, *Region) {
	w.Total++
	w.Farm.Register(a)
	order := w.route(a)
	if len(order) == 0 {
		w.Outcome[RefRegionDown]++
		w.Farm.Forget(a.ID)
		return RefRegionDown, nil
	}
	var last Refusal
	for _, r := range order {
		ref, _ := r.Submit(a)
		if ref == Accepted {
			w.Outcome[Accepted]++
			return Accepted, r
		}
		last = ref
		if ref != RefCredits && ref != RefRegionDown {
			break
		}
	}
	w.Outcome[last]++
	w.Farm.Forget(a.ID)
	return last, nil
}

// APIRunID hands out ids for runs submitted through the HTTP API (above the load generator's range).
func (w *World) APIRunID() int64 { w.apiID++; return 100_000_000 + w.apiID }

// Start schedules the per-minute ticks and runs the clock to `until`.
func (w *World) Start() {
	for _, r := range w.Regions {
		r := r
		var tick func()
		tick = func() {
			r.tick()
			for t := ResType(0); t < NTypes; t++ {
				for _, b := range r.active[t] {
					b.IdleSec += int64(len(b.freeSlots)) * 60
				}
			}
			w.Clock.After(60, tick)
		}
		w.Clock.At(60, tick)
	}
	var wt func()
	wt = func() {
		w.checkConc()
		if w.OnTick != nil {
			w.OnTick(w.Clock.Now())
		}
		w.Clock.After(60, wt)
	}
	w.Clock.At(60, wt)
}

func (w *World) logEvent(format string, a ...any) {
	e := fmt.Sprintf("%s  %s", fmtT(w.Clock.Now()), fmt.Sprintf(format, a...))
	w.Events = append(w.Events, e)
	if len(w.Events) > 300 {
		w.Events = w.Events[len(w.Events)-200:]
	}
}

// --- fault and control injection ------------------------------------------

// Partition cuts or restores the link. Both regions keep working.
func (w *World) Partition(cut bool) {
	if cut == !w.Link.up {
		return
	}
	w.Link.up = !cut
	w.Link.Since = w.Clock.Now()
	if cut {
		w.Link.Cuts++
		w.logEvent("LINK CUT: regions cannot see each other")
	} else {
		w.logEvent("LINK RESTORED: regions reconnect")
		for _, r := range w.Regions {
			r.markDirty()
		}
	}
}

// KillWorkers kills up to n busy workers in a region (chosen by seed order).
func (w *World) KillWorkers(region int8, n int) int {
	r := w.Regions[region]
	rng := w.Clock.Stream(fmt.Sprintf("kill/%d/%d", region, w.Clock.Now()))
	killed := 0
	if len(r.running) == 0 {
		return 0
	}
	start := rng.IntN(len(r.running))
	for i := 0; i < len(r.running) && killed < n; i++ {
		run := r.running[(start+i)%len(r.running)]
		if w.Farm.KillWorker(run.Slot) {
			killed++
		}
	}
	w.logEvent("KILL %d workers in %s", killed, r.Name)
	return killed
}

// SetLedgerDown makes a region's ledger unavailable (or available again).
// The region keeps placing; postings queue in a local spool (R6).
func (w *World) SetLedgerDown(region int8, down bool) {
	r := w.Regions[region]
	r.led.SetDown(down)
	if down {
		w.logEvent("LEDGER DOWN in %s: placement continues, postings spool locally", r.Name)
	} else {
		w.logEvent("LEDGER UP in %s: spool drains", r.Name)
		r.led.Flush()
	}
}

// Drained reports whether no run is queued or running anywhere.
func (w *World) Drained() bool {
	for _, r := range w.Regions {
		if len(r.runs) > 0 {
			return false
		}
		for t := ResType(0); t < NTypes; t++ {
			if len(r.active[t]) > 0 {
				return false
			}
		}
	}
	return true
}

// checkConc samples every tenant's running count across both regions against
// its plan limit. Called every simulated minute.
func (w *World) checkConc() {
	e, we := w.Regions[0], w.Regions[1]
	for _, t := range w.Dir.Tenants {
		n := e.ts[t.ID].running + we.ts[t.ID].running
		if ex := n - Plans[t.Plan].Conc; ex > 0 {
			w.ConcViolMin++
			if ex > w.MaxConcExcess {
				w.MaxConcExcess = ex
			}
		}
	}
}

// TenantStat is what one tenant did across both regions (reporting only; the
// ledger remains the record of money).
type TenantStat struct {
	Admitted, Refused, Done, TimedOut int64
	RanSec                            int64 // seconds of grid time used by completed attempts
	BilledMin                         int64
	FreeMin                           int64 // minutes run on the grid and not billed (lost attempts)
	LostAttempts, BilledLost          int64
	MaxRunning                        int // highest simultaneous runs across both regions
}

// Bought is the credits the tenant purchased; Spent is what it was charged.
func (w *World) Bought(t *Tenant) (n int64) {
	for _, r := range w.Regions {
		n -= r.bal(source(t.Node))
	}
	return
}

func (w *World) Spent(t *Tenant) (n int64) {
	for _, r := range w.Regions {
		for _, p := range t.Projects {
			n += r.bal(revenue(p.Node))
		}
	}
	return
}
