package grid

import (
	"fmt"
	"sort"

	"rungrid/internal/ledger"
)

// Snapshot is what the one-page UI shows. It is built on the simulation
// goroutine, so it is always a consistent instant.
type Snapshot struct {
	T       int64        `json:"t"`
	Clock   string       `json:"clock"`
	Link    LinkView     `json:"link"`
	Regions []RegionView `json:"regions"`
	Tenants []TenantView `json:"tenants"`
	Ledger  []LedgerView `json:"ledger"`
	Events  []string     `json:"events"`
	Totals  TotalsView   `json:"totals"`
}

type LinkView struct {
	Up    bool   `json:"up"`
	Since string `json:"since"`
	Cuts  int    `json:"cuts"`
}

type TotalsView struct {
	Submitted int64            `json:"submitted"`
	Accepted  int64            `json:"accepted"`
	Refused   map[string]int64 `json:"refused"`
	MaxConc   int              `json:"maxConcExcess"`
}

type SlotView struct {
	Run     int64  `json:"run,omitempty"`
	Tenant  string `json:"tenant,omitempty"`
	Est     int32  `json:"est,omitempty"`
	Elapsed int64  `json:"elapsed,omitempty"`
	Booked  int64  `json:"booked,omitempty"` // booking id (positive) reserving this slot
	Quiet   int64  `json:"quiet,omitempty"`  // seconds since last heartbeat
	Attempt int    `json:"attempt,omitempty"`
}

type TypeView struct {
	Name   string     `json:"name"`
	Busy   int        `json:"busy"`
	Total  int        `json:"total"`
	Queued int        `json:"queued"`
	Slots  []SlotView `json:"slots"`
}

type QueueView struct {
	Run    int64  `json:"run"`
	Tenant string `json:"tenant"`
	Plan   string `json:"plan"`
	Type   string `json:"type"`
	Waited int64  `json:"waited"`
	Urgent bool   `json:"urgent,omitempty"`
}

type BookingView struct {
	ID    int64  `json:"id"`
	T     string `json:"tenant"`
	Type  string `json:"type"`
	N     int    `json:"n"`
	Held  int    `json:"held"`
	Busy  int    `json:"busy"`
	Start string `json:"start"`
	End   string `json:"end"`
	State string `json:"state"`
	Cost  int64  `json:"cost"`
}

type RegionView struct {
	Name       string           `json:"name"`
	Alive      bool             `json:"alive"`
	LedgerDown bool             `json:"ledgerDown"`
	Pending    int              `json:"pendingEntries"`
	Queued     int              `json:"queued"`
	Running    int              `json:"running"`
	Backlog    int              `json:"tenantBacklog"`
	Types      []TypeView       `json:"types"`
	Queue      []QueueView      `json:"queue"`
	Bookings   []BookingView    `json:"bookings"`
	Stats      map[string]int64 `json:"stats"`
	Log        []string         `json:"log"`
}

type TenantView struct {
	Name   string `json:"name"`
	Plan   string `json:"plan"`
	AvailE int64  `json:"availE"`
	AvailW int64  `json:"availW"`
	HoldE  int64  `json:"holdE"`
	HoldW  int64  `json:"holdW"`
	Spent  int64  `json:"spent"`
	RunE   int    `json:"runE"`
	RunW   int    `json:"runW"`
	Limit  int    `json:"limit"`
	LimitE int64  `json:"limitE"`
	LimitW int64  `json:"limitW"`
	Queued int    `json:"queued"`
}

type LedgerView struct {
	T      string `json:"t"`
	Region string `json:"region"`
	Tenant string `json:"tenant"`
	What   string `json:"what"`
	Acct   string `json:"acct"`
	Amount int64  `json:"amount"`
	Ref    string `json:"ref"`
	Units  int32  `json:"units,omitempty"`
}

// Snapshot builds the view. maxTenants caps the tenant table.
func (w *World) Snapshot(maxTenants int) *Snapshot {
	now := w.Clock.Now()
	s := &Snapshot{T: int64(now), Clock: fmtT(now), Events: tail(w.Events, 12)}
	s.Link = LinkView{Up: w.Link.up, Since: fmtT(w.Link.Since), Cuts: w.Link.Cuts}
	ref := map[string]int64{}
	for i := Refusal(1); i < NRefusal; i++ {
		if w.Outcome[i] > 0 {
			ref[i.String()] = w.Outcome[i]
		}
	}
	s.Totals = TotalsView{Submitted: w.Total, Accepted: w.Outcome[Accepted], Refused: ref, MaxConc: w.MaxConcExcess}
	for _, r := range w.Regions {
		rv := RegionView{Name: r.Name, Alive: r.alive, LedgerDown: r.led.Down(), Running: len(r.running), Log: tail(r.Log, 8)}
		pe, _ := r.led.Pending()
		rv.Pending = pe
		for t := ResType(0); t < NTypes; t++ {
			tv := TypeView{Name: t.String(), Total: len(r.slots[t]), Busy: r.busy[t], Slots: []SlotView{}}
			for c := 0; c < 4; c++ {
				tv.Queued += r.heaps[t][c].live
			}
			rv.Queued += tv.Queued
			if len(r.slots[t]) <= 64 {
				for _, sl := range r.slots[t] {
					sv := SlotView{}
					if sl.Booking != nil {
						sv.Booked = -sl.Booking.ID
					}
					if sl.Run != nil {
						sv.Run, sv.Tenant, sv.Est = sl.Run.ID, sl.Run.T.Name, sl.Run.EstMin
						sv.Elapsed = int64(now - sl.Run.StartedAt)
						sv.Quiet = int64(now - sl.Run.LastHB)
						sv.Attempt = sl.Run.Attempt
					}
					tv.Slots = append(tv.Slots, sv)
				}
			}
			rv.Types = append(rv.Types, tv)
		}
		for _, ts := range r.ts {
			if ts != nil {
				rv.Backlog += ts.blen()
			}
		}
		rv.Queue = r.topQueue(12)
		rv.Bookings = []BookingView{}
		for _, b := range r.bookings {
			if b.State == ledger.RBookingDone && now-b.End > 3600 {
				continue
			}
			busy := 0
			for _, sl := range b.slots {
				if sl.Run != nil {
					busy++
				}
			}
			st := map[ledger.RunState]string{ledger.RQueued: "upcoming", ledger.RBookingActive: "ACTIVE", ledger.RBookingDone: "done"}[b.State]
			rv.Bookings = append(rv.Bookings, BookingView{ID: -b.ID, T: b.T.Name, Type: b.Type.String(), N: b.N, Held: len(b.slots), Busy: busy,
				Start: fmtT(b.Start), End: fmtT(b.End), State: st, Cost: b.Cost})
			if len(rv.Bookings) >= 6 {
				break
			}
		}
		rv.Stats = map[string]int64{"started": r.Stats.Started, "done": r.Stats.Done, "lost": r.Stats.Lost, "restarts": r.Stats.Restarts,
			"preempted": r.Stats.Preempted, "stale reports fenced": r.Stats.Stale, "duplicate reports": r.Stats.Dup, "max wait s": int64(r.Stats.WaitMax),
			"billed min": r.led.Units, "absorbed min": r.Stats.AbsorbedMin, "lease pulls": r.Stats.Pulls}
		s.Regions = append(s.Regions, rv)
	}
	s.Tenants = w.tenantViews(maxTenants)
	s.Ledger = []LedgerView{}
	var rec []ledger.Entry
	for _, r := range w.Regions {
		rec = append(rec, r.led.Recent(14)...)
	}
	sort.SliceStable(rec, func(i, j int) bool { return rec[i].T > rec[j].T })
	for i, e := range rec {
		if i >= 18 {
			break
		}
		s.Ledger = append(s.Ledger, w.ledgerView(e))
	}
	return s
}

func tail(a []string, n int) []string {
	if len(a) <= n {
		return append([]string{}, a...)
	}
	return append([]string{}, a[len(a)-n:]...)
}

func (r *Region) topQueue(n int) []QueueView {
	out := []QueueView{}
	now := r.now()
	for c := 0; c < 4 && len(out) < n; c++ {
		for t := ResType(0); t < NTypes; t++ {
			h := &r.heaps[t][c]
			var picks []hentry
			for _, e := range h.a {
				if e.valid() {
					picks = append(picks, e)
				}
			}
			sort.Slice(picks, func(i, j int) bool { return picks[i].key < picks[j].key })
			for i := 0; i < len(picks) && i < 4; i++ {
				run := picks[i].run
				out = append(out, QueueView{Run: run.ID, Tenant: run.T.Name, Plan: run.T.Plan.String(), Type: run.Type.String(),
					Waited: int64(now - run.EligibleAt), Urgent: c == 0})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Waited > out[j].Waited })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func (w *World) tenantViews(maxN int) []TenantView {
	all := []TenantView{}
	for _, t := range w.Dir.Tenants {
		tv := TenantView{Name: t.Name, Plan: t.Plan.String(), Limit: Plans[t.Plan].Conc}
		for _, r := range w.Regions {
			a := r.bal(lease(t.Node, r.ID))
			h := int64(0)
			for _, p := range t.Projects {
				a += r.bal(lease(p.Node, r.ID))
				h += r.bal(hold(p.Node, r.ID))
			}
			ts := r.ts[t.ID]
			if r.ID == East {
				tv.AvailE, tv.HoldE, tv.RunE = a, h, ts.running
				tv.LimitE = r.bal(conc(t.Node, r.ID))
			} else {
				tv.AvailW, tv.HoldW, tv.RunW = a, h, ts.running
				tv.LimitW = r.bal(conc(t.Node, r.ID))
			}
			tv.Queued += ts.blen() + ts.inHeap
		}
		for _, p := range t.Projects {
			tv.Spent += w.Regions[0].bal(revenue(p.Node)) + w.Regions[1].bal(revenue(p.Node))
		}
		all = append(all, tv)
	}
	if len(all) > maxN {
		// enterprise and team always; then the busiest of the rest
		var keep, rest []TenantView
		for _, t := range all {
			if t.Plan != "Free" {
				keep = append(keep, t)
			} else {
				rest = append(rest, t)
			}
		}
		sort.SliceStable(rest, func(i, j int) bool {
			return rest[i].RunE+rest[i].RunW+rest[i].Queued > rest[j].RunE+rest[j].RunW+rest[j].Queued
		})
		all = append(keep, rest...)
		if len(all) > maxN {
			all = all[:maxN]
		}
	}
	return all
}

func (w *World) ledgerView(e ledger.Entry) LedgerView {
	name := fmt.Sprint(e.Tenant)
	if t := w.Dir.ByID[e.Tenant]; t != nil {
		name = t.Name
	}
	ref := ""
	switch {
	case e.Ref > 0:
		ref = fmt.Sprintf("run %d", e.Ref)
	case e.Ref < 0:
		ref = fmt.Sprintf("booking %d", -e.Ref)
	}
	acct := e.Acct.Kind.String()
	if e.Acct.Kind == ledger.Lease || e.Acct.Kind == ledger.Hold {
		acct += "/" + RegionName(e.Acct.Region)
	}
	return LedgerView{T: fmtT(Time(e.T)), Region: RegionName(e.Region), Tenant: name, What: e.Reason.Describe(), Acct: acct, Amount: e.Amount, Ref: ref, Units: e.Units}
}
