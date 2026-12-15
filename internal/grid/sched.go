package grid

import (
	"fmt"
	"sort"

	"rungrid/internal/ledger"
)

// A plain placement policy on purpose: four classes (urgent, high, normal,
// low) per resource type, FIFO within a class. Priority is the plan. A run
// that has waited AgingSec is promoted to urgent (R3 bends so that R4 can hold);
// one that has waited MaxWaitSec is refused, uncharged.

type hentry struct {
	run *Run
	gen int
	key int64
}

type runHeap struct {
	a    []hentry
	live int
}

func (h *runHeap) less(i, j int) bool {
	if h.a[i].key != h.a[j].key {
		return h.a[i].key < h.a[j].key
	}
	return h.a[i].run.ID < h.a[j].run.ID
}

func (h *runHeap) push(e hentry) {
	h.a = append(h.a, e)
	i := len(h.a) - 1
	for i > 0 {
		p := (i - 1) / 2
		if !h.less(i, p) {
			break
		}
		h.a[i], h.a[p] = h.a[p], h.a[i]
		i = p
	}
}

func (h *runHeap) pop() hentry {
	top := h.a[0]
	n := len(h.a) - 1
	h.a[0] = h.a[n]
	h.a[n] = hentry{}
	h.a = h.a[:n]
	i := 0
	for {
		l, r, m := 2*i+1, 2*i+2, i
		if l < n && h.less(l, m) {
			m = l
		}
		if r < n && h.less(r, m) {
			m = r
		}
		if m == i {
			break
		}
		h.a[i], h.a[m] = h.a[m], h.a[i]
		i = m
	}
	return top
}

func (e hentry) valid() bool { return e.run.hgen == e.gen && e.run.State == ledger.RQueued }

type tlEntry struct {
	run *Run
	gen int
	at  Time
}

func classOf(run *Run) int {
	if run.Urgent {
		return 0
	}
	return Plans[run.T.Plan].Class
}

// enqueueEligible makes a run visible to the scheduler.
func (r *Region) enqueueEligible(run *Run) {
	now := r.now()
	run.EligibleAt = now
	run.tlGen++
	run.hgen++
	run.State = ledger.RQueued
	r.timeline = append(r.timeline, tlEntry{run: run, gen: run.tlGen, at: now})
	r.armAge()
	c := classOf(run)
	run.hclass = int8(c)
	run.inQ = true
	h := &r.heaps[run.Type][c]
	h.push(hentry{run: run, gen: run.hgen, key: int64(run.Arrive)})
	h.live++
}

// armAge keeps one timer set for the next aging or refusal deadline, so R4 is
// enforced to the second, not to the next minute tick.
func (r *Region) armAge() {
	if !r.alive {
		return
	}
	var d Time = -1
	if r.tlAge < len(r.timeline) {
		d = r.timeline[r.tlAge].at + r.pol.AgingSec
	}
	if r.tlRef < len(r.timeline) {
		if x := r.timeline[r.tlRef].at + r.pol.MaxWaitSec; d < 0 || x < d {
			d = x
		}
	}
	if d < 0 || (r.ageAt != 0 && r.ageAt <= d) {
		return
	}
	r.ageAt = d
	r.clk.At(d, func() {
		if r.ageAt != d {
			return
		}
		r.ageAt = 0
		if !r.alive {
			return
		}
		r.ageQueue()
		r.armAge()
		r.markDirty()
	})
}

// dequeued marks a run as no longer waiting in a heap.
func (r *Region) dequeued(run *Run) {
	if run.inQ {
		r.heaps[run.Type][run.hclass].live--
		run.inQ = false
	}
}

// ageQueue promotes long waiters (R3 gives way) and refuses the ones past the
// promise (R4 is kept by refusing, not by silently breaking it).
func (r *Region) ageQueue() {
	now := r.now()
	for r.tlAge < len(r.timeline) && r.timeline[r.tlAge].at+r.pol.AgingSec <= now {
		e := r.timeline[r.tlAge]
		r.tlAge++
		run := e.run
		if run.tlGen == e.gen && run.State == ledger.RQueued && run.hclass != 0 {
			r.dequeued(run)
			run.Urgent = true
			run.hgen++
			run.hclass = 0
			run.inQ = true
			h := &r.heaps[run.Type][0]
			h.push(hentry{run: run, gen: run.hgen, key: int64(run.Arrive)})
			h.live++
		}
	}
	for r.tlRef < len(r.timeline) && r.timeline[r.tlRef].at+r.pol.MaxWaitSec <= now {
		e := r.timeline[r.tlRef]
		r.tlRef++
		run := e.run
		if run.tlGen == e.gen && run.State == ledger.RQueued {
			r.logf("run %d (%s) refused: waited %ds for %s", run.ID, run.T.Name, now-run.EligibleAt, run.Type)
			ts := r.ts[run.T.ID]
			if ts.inHeap > 0 {
				ts.inHeap--
			}
			r.dequeued(run)
			why := RefWaitTooLong
			if run.creditWait {
				why = RefStartCredits
			}
			r.refuse(run, why)
			r.releaseTenant(ts)
		}
	}
	if r.tlRef > 4096 && r.tlRef*2 > len(r.timeline) && r.tlAge >= r.tlRef {
		r.timeline = append([]tlEntry(nil), r.timeline[r.tlRef:]...)
		r.tlAge -= r.tlRef
		r.tlRef = 0
	}
}

// pump is the place stage: hand free slots to waiting runs, best class first.
func (r *Region) pump() {
	for t := ResType(0); t < NTypes; t++ {
		r.pumpType(t)
	}
}

func (r *Region) bookedFreeAny(t ResType) bool {
	for _, b := range r.active[t] {
		if len(b.freeSlots) > 0 {
			return true
		}
	}
	return false
}

func (r *Region) pumpType(t ResType) {
	if len(r.slots[t]) == 0 {
		return
	}
	var skipped []hentry
	scanned := 0
	for scanned < 200 && (len(r.free[t]) > 0 || r.bookedFreeAny(t)) {
		var e hentry
		found := false
		for c := 0; c < 4 && !found; c++ {
			h := &r.heaps[t][c]
			for len(h.a) > 0 {
				top := h.pop()
				if top.valid() {
					e, found = top, true
					break
				}
			}
		}
		if !found {
			break
		}
		run := e.run
		if !r.topUpForStart(run) {
			skipped = append(skipped, e)
			scanned++
			continue
		}
		if b := r.activeBy[t][run.T.ID]; b != nil && len(b.freeSlots) > 0 {
			s := b.freeSlots[len(b.freeSlots)-1]
			b.freeSlots = b.freeSlots[:len(b.freeSlots)-1]
			r.dequeued(run)
			r.start(run, s, b)
			continue
		}
		if len(r.free[t]) > 0 && r.canPlaceUnbooked(run) {
			s := r.free[t][len(r.free[t])-1]
			r.free[t] = r.free[t][:len(r.free[t])-1]
			r.dequeued(run)
			r.start(run, s, nil)
			continue
		}
		skipped = append(skipped, e)
		scanned++
	}
	for _, e := range skipped {
		r.heaps[t][e.run.hclass].push(e)
	}
}

// canPlaceUnbooked is the booking guard (R9): do not start a run that may still
// be running when a booking starts, if that would leave fewer free slots than
// the booking needs. The check uses Guard x the tenant's own estimate.
func (r *Region) canPlaceUnbooked(run *Run) bool {
	t := run.Type
	horizon := r.now() + Time(r.pol.Guard*float64(run.EstMin)*60)
	for _, b := range r.bookings {
		if b.Type != t || b.State == ledger.RBookingDone || b.Start <= r.now() || b.Start >= horizon {
			continue
		}
		busy := 1
		for _, s := range r.slots[t] {
			if s.Run != nil && s.Booking == nil && s.ExpEnd > b.Start {
				busy++
			}
		}
		committed := 0
		for _, o := range r.bookings {
			if o.Type == t && o.State != ledger.RBookingDone && o.Start <= b.Start && o.End > b.Start {
				committed += o.N
			}
		}
		if busy > len(r.slots[t])-committed {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Bookings
// ---------------------------------------------------------------------------

// CreateBooking accepts a booking of n slots of one type for a future window,
// holding the whole cost up front.
func (r *Region) CreateBooking(t *Tenant, p *Project, typ ResType, n int, start, end Time) (*Booking, Refusal) {
	if !r.alive {
		return nil, RefRegionDown
	}
	if n <= 0 || end <= start || start < r.now() || n > len(r.slots[typ]) {
		return nil, RefBooking
	}
	committed := 0
	for _, o := range r.bookings {
		if o.Type == typ && o.State != ledger.RBookingDone && o.Start < end && start < o.End {
			committed += o.N
		}
	}
	if committed+n > len(r.slots[typ]) {
		return nil, RefBooking
	}
	minutes := int64((end - start) / 60)
	cost := int64(n) * minutes * Rate[typ]
	if !r.ensureCredits(p, cost) {
		return nil, RefCredits
	}
	r.w.nextBooking--
	b := &Booking{ID: r.w.nextBooking, T: t, P: p, Type: typ, N: n, Start: start, End: end, Cost: cost, Region: r, State: ledger.RQueued}
	now := int64(r.now())
	r.led.Post(now, ledger.BookHold, b.ID, 0, t.ID, 0,
		ledger.Leg{A: lease(p.Node, r.ID), Amt: -cost}, ledger.Leg{A: hold(p.Node, r.ID), Amt: cost})
	r.led.RunEvent(ledger.RunEvent{Run: b.ID, T: int32(now), State: ledger.RQueued, Tenant: t.ID, Node: p.Node, Typ: int8(typ), Est: int32(n), Hold: cost, Note: int32(start)})
	r.bookings = append(r.bookings, b)
	r.w.Bookings = append(r.w.Bookings, b)
	r.scheduleBooking(b)
	r.markDirty()
	return b, Accepted
}

func (r *Region) scheduleBooking(b *Booking) {
	r.clk.At(b.Start, func() { b.Region.activateBooking(b) })
	r.clk.At(b.End, func() { b.Region.finishBooking(b) })
}

// activateBooking makes N slots free for the tenant the moment its window
// starts (R9). Free slots first; then pre-empt other tenants' runs, newest
// first (least work lost). Pre-emption is for capacity, not billing, so R2
// holds; the restart is free (R7) and the platform eats the wasted minutes.
func (r *Region) activateBooking(b *Booking) {
	if !r.alive || b.State != ledger.RQueued {
		return
	}
	t := b.Type
	r.adoptOwn(b)
	need := b.N - len(b.slots) - len(r.free[t])
	if need > 0 {
		var victims []*Run
		for _, run := range r.running {
			if run.Type == t && run.Slot.Booking == nil && run.T != b.T {
				victims = append(victims, run)
			}
		}
		sort.Slice(victims, func(i, j int) bool {
			if victims[i].StartedAt != victims[j].StartedAt {
				return victims[i].StartedAt > victims[j].StartedAt
			}
			return victims[i].ID < victims[j].ID
		})
		for i := 0; i < need && i < len(victims); i++ {
			v := victims[i]
			r.logf("booking %d: pre-empting run %d (%s) on %s", -b.ID, v.ID, v.T.Name, t)
			r.w.Farm.Cancel(v)
			r.lose(v, ledger.RPreempted)
		}
	}
	for len(b.slots) < b.N && len(r.free[t]) > 0 {
		s := r.free[t][len(r.free[t])-1]
		r.free[t] = r.free[t][:len(r.free[t])-1]
		s.Booking = b
		b.slots = append(b.slots, s)
		b.freeSlots = append(b.freeSlots, s)
	}
	b.Short = b.N - len(b.slots)
	b.State = ledger.RBookingActive
	if r.activeBy[t] == nil {
		r.activeBy[t] = map[int32]*Booking{}
	}
	r.activeBy[t][b.T.ID] = b
	r.active[t] = append(r.active[t], b)
	r.led.RunEvent(ledger.RunEvent{Run: b.ID, T: int32(r.now()), State: ledger.RBookingActive, Tenant: b.T.ID, Node: b.P.Node, Typ: int8(t), Est: int32(len(b.slots)), Hold: b.Cost})
	r.logf("booking %d active: %s holds %d x %s (short %d)", -b.ID, b.T.Name, len(b.slots), t, b.Short)
	r.markDirty()
}

// finishBooking ends the window: slots return to the pool, the booker pays for
// the whole window, idle or not.
func (r *Region) finishBooking(b *Booking) {
	if !r.alive || b.State != ledger.RBookingActive {
		return
	}
	t := b.Type
	for _, s := range b.slots {
		s.Booking = nil
		if s.Run == nil {
			r.free[t] = append(r.free[t], s)
		}
	}
	b.freeSlots = nil
	delete(r.activeBy[t], b.T.ID)
	for i, o := range r.active[t] {
		if o == b {
			r.active[t] = append(r.active[t][:i], r.active[t][i+1:]...)
			break
		}
	}
	b.State = ledger.RBookingDone
	now := int64(r.now())
	slotMin := int(int64(b.N) * int64(b.End-b.Start) / 60)
	r.led.Post(now, ledger.BookCharge, b.ID, 0, b.T.ID, slotMin,
		ledger.Leg{A: hold(b.P.Node, r.ID), Amt: -b.Cost, Why: ledger.BookCharge}, ledger.Leg{A: revenue(b.P.Node), Amt: b.Cost, Why: ledger.BookCharge})
	r.led.RunEvent(ledger.RunEvent{Run: b.ID, T: int32(now), State: ledger.RBookingDone, Tenant: b.T.ID, Node: b.P.Node, Typ: int8(t), Note: int32(b.IdleSec / 60)})
	r.logf("booking %d done: %s charged %d credits, idle slot-minutes %d", -b.ID, b.T.Name, b.Cost, b.IdleSec/60)
	r.markDirty()
}

func (r *Region) String() string { return fmt.Sprintf("region %s", r.Name) }

// adoptOwn lets the booker's own running runs keep the slots they already
// hold: those slots count toward the booking, and the run's minutes inside
// the window are covered by the booking (not billed twice).
func (r *Region) adoptOwn(b *Booking) {
	for _, run := range r.running {
		if len(b.slots) >= b.N {
			return
		}
		if run.Type == b.Type && run.T == b.T && run.Slot != nil && run.Slot.Booking == nil {
			run.Slot.Booking = b
			run.Booked = b
			b.slots = append(b.slots, run.Slot)
		}
	}
}
