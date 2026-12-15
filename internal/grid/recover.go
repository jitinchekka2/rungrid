package grid

import (
	"context"
	"fmt"
	"sort"

	"rungrid/internal/ledger"
)

// KillRegion crashes one copy of the service now and restarts it after
// downFor. Memory is lost; the database and the local spool survive.
func (w *World) KillRegion(id int8, downFor Time) {
	r := w.Regions[id]
	if !r.alive {
		return
	}
	r.crash()
	w.logEvent("KILL %s service: memory lost, restarting in %ds", r.Name, downFor)
	w.Clock.After(downFor, func() { w.restart(r) })
}

func (w *World) restart(r *Region) {
	if r.alive {
		return
	}
	if r.led.Down() {
		// cannot rebuild from a database we cannot reach: stay down, retry
		w.Clock.After(60, func() { w.restart(r) })
		return
	}
	if err := r.recover(w.ctx); err != nil {
		panic(fmt.Sprintf("recover %s: %v", r.Name, err))
	}
	w.logEvent("%s service restarted: state rebuilt from ledger", r.Name)
}

// crash wipes everything a process would lose.
func (r *Region) crash() {
	lost := r.led.Crash()
	r.Stats.CrashLost += int64(lost)
	r.alive = false
	r.wipe()
	r.logf("service killed (%d unflushed entries lost)", lost)
}

func (r *Region) wipe() {
	for t := ResType(0); t < NTypes; t++ {
		for _, s := range r.slots[t] {
			s.Run, s.Booking, s.ExpEnd = nil, nil, 0
		}
		r.free[t] = r.free[t][:0]
		r.busy[t] = 0
		for c := 0; c < 4; c++ {
			r.heaps[t][c] = runHeap{}
		}
		r.active[t] = nil
		r.activeBy[t] = nil
	}
	for _, ts := range r.ts {
		if ts != nil {
			*ts = tstate{T: ts.T}
		}
	}
	r.timeline, r.tlAge, r.tlRef, r.ageAt = nil, 0, 0, 0
	r.running = nil
	r.runs = map[int64]*Run{}
	r.seen = map[int64]bool{}
	r.bookings = nil
	r.dirty = false
	r.flushArmed = false
	r.lastFlush = r.now()
}

type evRow struct {
	run            int64
	t              int32
	state, attempt int16
	tenant, node   int32
	typ            int16
	est            int32
	hold           int64
	slot           int32
	epoch          int32
}

// durableState is everything a restarting region reads back from its
// database: balances, the latest event of every live run and booking, when
// each live run first arrived, the sequence high-water marks, and the number
// of the incarnation that is starting (already made durable).
type durableState struct {
	bal    map[ledger.Acct]int64
	maxSeq int64
	maxTxn uint64
	live   []evRow
	arrive map[int64]Time
	epoch  int32
	// holds is what the ledger holds for each live run. The hold copied into a
	// run's last event can be stale: the top-up before placement writes no
	// event, so a run that was topped up and then not placed would come back
	// with its admission hold and strand the difference.
	holds map[int64]int64
	// quota is each tenant's admissions and free restarts used so far in this
	// region, so a crash does not hand out a fresh free-restart quota.
	quota map[int32]quotaUse
}

type quotaUse struct{ admits, freeRes int }

// recover rebuilds a region from its database: balances from the entries,
// runs from their last recorded event. Workers kept running meanwhile.
func (r *Region) recover(ctx context.Context) error {
	ds, err := r.loadDurable(ctx)
	if err != nil {
		return err
	}
	r.rebuild(ds)
	return nil
}

func (r *Region) loadDurable(ctx context.Context) (durableState, error) {
	var ds durableState
	wr := r.w.Writers[r.ID]
	if wr == nil {
		return ds, fmt.Errorf("no database")
	}
	r.led.Flush()
	conn := wr.Read()
	// The new incarnation number is committed before anything else happens, so
	// no two incarnations of this region ever share one (see Fence).
	if err := conn.QueryRow(ctx, `INSERT INTO incarnations (region, n)
	  SELECT $1, coalesce(max(n),0)+1 FROM incarnations WHERE region=$1 RETURNING n`, int16(r.ID)).Scan(&ds.epoch); err != nil {
		return ds, err
	}
	bal, err := wr.Derive(ctx)
	if err != nil {
		return ds, err
	}
	ds.bal = bal
	var maxTxn int64
	if err := conn.QueryRow(ctx, `SELECT coalesce(max(seq),0) FROM run_events WHERE region=$1`, int16(r.ID)).Scan(&ds.maxSeq); err != nil {
		return ds, err
	}
	if err := conn.QueryRow(ctx, `SELECT coalesce(max(txn),0) FROM entries WHERE region=$1`, int16(r.ID)).Scan(&maxTxn); err != nil {
		return ds, err
	}
	ds.maxTxn = uint64(maxTxn) & (1<<56 - 1)
	rows, err := conn.Query(ctx, `SELECT run,t,state,attempt,tenant,node,typ,est,hold,slot,epoch FROM (
	  SELECT DISTINCT ON (run) run,t,state,attempt,tenant,node,typ,est,hold,slot,epoch FROM run_events WHERE region=$1 ORDER BY run, seq DESC) x
	  WHERE state IN ($2,$3,$4)`, int16(r.ID), int16(ledger.RQueued), int16(ledger.RRunning), int16(ledger.RBookingActive))
	if err != nil {
		return ds, err
	}
	for rows.Next() {
		var e evRow
		if err := rows.Scan(&e.run, &e.t, &e.state, &e.attempt, &e.tenant, &e.node, &e.typ, &e.est, &e.hold, &e.slot, &e.epoch); err != nil {
			rows.Close()
			return ds, err
		}
		ds.live = append(ds.live, e)
	}
	rows.Close()
	ids := make([]int64, 0, len(ds.live))
	for _, e := range ds.live {
		if e.run > 0 {
			ids = append(ids, e.run)
		}
	}
	ds.arrive = map[int64]Time{}
	if len(ids) > 0 {
		rows, err := conn.Query(ctx, `SELECT run, min(t) FROM run_events WHERE region=$1 AND run = ANY($2) GROUP BY run`, int16(r.ID), ids)
		if err != nil {
			return ds, err
		}
		for rows.Next() {
			var id int64
			var t int32
			if err := rows.Scan(&id, &t); err != nil {
				rows.Close()
				return ds, err
			}
			ds.arrive[id] = Time(t)
		}
		rows.Close()
	}
	ds.holds = map[int64]int64{}
	if len(ids) > 0 {
		rows, err := conn.Query(ctx, `SELECT ref, sum(amount) FROM entries WHERE region=$1 AND kind=$2 AND ref = ANY($3) GROUP BY ref`,
			int16(r.ID), int16(ledger.Hold), ids)
		if err != nil {
			return ds, err
		}
		for rows.Next() {
			var id, v int64
			if err := rows.Scan(&id, &v); err != nil {
				rows.Close()
				return ds, err
			}
			ds.holds[id] = v
		}
		rows.Close()
	}
	ds.quota = map[int32]quotaUse{}
	rows, err = conn.Query(ctx, `SELECT tenant,
	    count(*) FILTER (WHERE state=$2 AND attempt=0 AND run>0),
	    count(*) FILTER (WHERE state=$3 AND free)
	  FROM run_events WHERE region=$1 GROUP BY tenant`, int16(r.ID), int16(ledger.RQueued), int16(ledger.RLost))
	if err != nil {
		return ds, err
	}
	for rows.Next() {
		var tenant int32
		var q quotaUse
		if err := rows.Scan(&tenant, &q.admits, &q.freeRes); err != nil {
			rows.Close()
			return ds, err
		}
		ds.quota[tenant] = q
	}
	rows.Close()
	return ds, nil
}

// rebuild restores the region's memory from what its database holds and
// brings it back up as incarnation ds.epoch.
func (r *Region) rebuild(ds durableState) {
	r.led.Load(ds.bal, ds.maxSeq, ds.maxTxn)
	r.epoch = ds.epoch
	live, arrive := ds.live, ds.arrive
	now := r.now()
	for t := ResType(0); t < NTypes; t++ {
		r.resetFreeAll(t)
	}
	sort.Slice(live, func(i, j int) bool {
		if arrive[live[i].run] != arrive[live[j].run] {
			return arrive[live[i].run] < arrive[live[j].run]
		}
		return live[i].run < live[j].run
	})
	var queued []*Run
	for _, e := range live {
		if e.run < 0 {
			continue
		}
		t, p := r.dir.ByID[e.tenant], r.dir.ByNode[e.node]
		if h, ok := ds.holds[e.run]; ok {
			e.hold = h
		}
		run := &Run{ID: e.run, T: t, P: p, Type: ResType(e.typ), EstMin: e.est, Arrive: arrive[e.run], Hold: e.hold,
			Attempt: int(e.attempt), Epoch: e.epoch, region: r, runIdx: -1, State: ledger.RunState(e.state)}
		r.runs[run.ID] = run
		r.seen[run.ID] = true
		ts := r.ts[t.ID]
		if run.State == ledger.RRunning {
			s := r.slots[run.Type][e.slot]
			s.Run, run.Slot = run, s
			r.busy[run.Type]++
			// LastHB restarts the liveness clock (workers kept running while we
			// were down). HBSeen stays at the start: the heartbeats this region saw
			// before the crash died with it, so it has no proof of life to bill on.
			run.StartedAt, run.LastHB, run.HBSeen = Time(e.t), now, Time(e.t)
			s.ExpEnd = run.StartedAt + Time(r.pol.Guard*float64(run.EstMin)*60)
			run.runIdx = len(r.running)
			r.running = append(r.running, run)
			ts.running++
		} else {
			run.State = ledger.RQueued
			run.Urgent = run.Attempt > 0 // a restarted run keeps its place at the front
			queued = append(queued, run)
		}
	}
	for t := ResType(0); t < NTypes; t++ {
		r.resetFreeAll(t)
	}
	// bookings: registry is the control-plane record; state comes from events
	for _, b := range r.w.Bookings {
		if b.Region != r {
			continue
		}
		b.slots, b.freeSlots = nil, nil
		r.bookings = append(r.bookings, b)
		for _, e := range live {
			if e.run == b.ID && ledger.RunState(e.state) == ledger.RBookingActive {
				b.State = ledger.RBookingActive
			}
		}
		if b.State == ledger.RBookingActive {
			r.reattach(b)
		}
	}
	for id, q := range ds.quota {
		if ts := r.ts[id]; ts != nil {
			ts.admits, ts.freeRes = q.admits, q.freeRes
		}
	}
	r.alive = true
	if n := r.w.Farm.Reconcile(r); n > 0 {
		r.logf("stopped %d workers whose attempts were lost in the crash", n)
	}
	for _, run := range queued {
		r.ts[run.T.ID].backlog = append(r.ts[run.T.ID].backlog, run)
	}
	for _, ts := range r.ts {
		if ts != nil {
			r.releaseTenant(ts)
		}
	}
	for _, b := range r.bookings {
		if b.State == ledger.RQueued && b.Start <= now {
			r.activateBooking(b)
		}
		if b.State == ledger.RBookingActive && b.End <= now {
			r.finishBooking(b)
		}
	}
	r.markDirty()
}

func (r *Region) resetFreeAll(t ResType) { r.resetFree(t) }

// reattach rebuilds an active booking's slot set after a restart.
func (r *Region) reattach(b *Booking) {
	t := b.Type
	r.adoptOwn(b)
	for len(b.slots) < b.N && len(r.free[t]) > 0 {
		s := r.free[t][len(r.free[t])-1]
		r.free[t] = r.free[t][:len(r.free[t])-1]
		s.Booking = b
		b.slots = append(b.slots, s)
		b.freeSlots = append(b.freeSlots, s)
	}
	if r.activeBy[t] == nil {
		r.activeBy[t] = map[int32]*Booking{}
	}
	r.activeBy[t][b.T.ID] = b
	r.active[t] = append(r.active[t], b)
}
