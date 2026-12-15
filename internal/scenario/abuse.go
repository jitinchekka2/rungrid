package scenario

import (
	"context"
	"fmt"
	"strings"

	"rungrid/internal/grid"
	"rungrid/internal/loadgen"
	"rungrid/internal/simclock"
)

// Abuse is one way a tenant can get minutes it did not pay for, or starve
// others, while staying inside the rules as written. Each case names the
// tenant that does it and the seed that shows it.
type Abuse struct {
	Key    string
	Title  string
	Rules  string
	Seed   uint64
	Mutate func(s *Spec, d *grid.Directory)
	Who    func(d *grid.Directory) *grid.Tenant
	Fix    string
}

func freeTenant(i int) func(d *grid.Directory) *grid.Tenant { return planTenant(grid.Free, i) }

func planTenant(p grid.Plan, i int) func(d *grid.Directory) *grid.Tenant {
	return func(d *grid.Directory) *grid.Tenant {
		n := 0
		for _, t := range d.Tenants {
			if t.Plan == p {
				if n == i {
					return t
				}
				n++
			}
		}
		return nil
	}
}

// Cases are the three abuse paths found by hunting with seeded runs.
func Cases() []Abuse {
	return []Abuse{
		{
			Key: "lowball", Seed: 1001,
			Title: "Lowball the estimate, run long, spend credits you do not have",
			Rules: "R2 (a running test is never killed for billing) + R1 (never spend more than you have)",
			Who:   planTenant(grid.Team, 0),
			Mutate: func(s *Spec, d *grid.Directory) {
				t := planTenant(grid.Team, 0)(d)
				s.Profiles = map[int32]loadgen.Profile{t.ID: {Lowball: true, LowballDurSec: 1200, Runs: 300, Type: grid.Mobile, TypeSet: true}}
			},
			Fix: "Hold is raised to 3x the estimate before a run is placed (credits must be there or the run waits); a run is stopped at 3x its own estimate.",
		},
		{
			Key: "crash-farm", Seed: 1002,
			Title: "Make your own test crash its host: the lost attempt is free, and so is the work it did",
			Rules: "R7 (a run we lose is restarted at no charge) + R8 (nobody gets minutes they did not pay for)",
			Who:   freeTenant(1),
			Mutate: func(s *Spec, d *grid.Directory) {
				t := freeTenant(1)(d)
				s.Profiles = map[int32]loadgen.Profile{t.ID: {Crashy: true, Runs: 20, Type: grid.Mac, TypeSet: true}}
			},
			Fix: "Each tenant gets a free-restart quota (the larger of 3 or 3% of its admitted runs). Lost attempts beyond it are billed for the minutes they ran.",
		},
		{
			Key: "double-concurrency", Seed: 1003,
			Title: "Use the concurrency limit twice: once per region",
			Rules: "R10 (each region keeps placing) + the concurrency limit (and so R3's fairness to others)",
			Who:   freeTenant(2),
			Mutate: func(s *Spec, d *grid.Directory) {
				t := freeTenant(2)(d)
				s.Profiles = map[int32]loadgen.Profile{t.ID: {Runs: 120, BurstAt: simclock.HM(2, 0), BurstSize: 100, Type: grid.Linux, TypeSet: true}}
			},
			Fix: "A tenant's concurrency limit is a pool split between the regions as a lease; a region places only within its share. Spare share moves only while the regions can talk.",
		},
	}
}

// Outcome is what one run of a case measured.
type Outcome struct {
	Policy       string
	Bought       int64
	Spent        int64
	Overspend    int64
	RanMin       int64
	BilledMin    int64
	FreeMin      int64
	Lost         int64
	TimedOut     int64
	Done         int64
	Refused      int64
	MaxRunning   int
	Limit        int
	GlobalExcess int
	ConcMinutes  int
	AuditOK      bool
	AuditFails   []string
}

// RunCase runs one abuse case under a policy on a fresh pair of databases.
func RunCase(ctx context.Context, a Abuse, pol grid.Policy, label string) (Outcome, error) {
	ws, err := Writers(ctx)
	if err != nil {
		return Outcome{}, err
	}
	defer ws[0].Close()
	defer ws[1].Close()
	spec := Spec{Name: a.Key, Seed: a.Seed, Scale: 1, Policy: pol, Chaos: true}
	spec.Defaults()
	probe := grid.BuildDirectory(1)
	a.Mutate(&spec, probe)
	w := Build(ctx, spec, ws)
	res := Run(ctx, w, spec)
	t := a.Who(w.Dir)
	st := w.TS[t.ID]
	o := Outcome{Policy: label, Bought: w.Bought(t), Spent: w.Spent(t), RanMin: (st.RanSec + 59) / 60, BilledMin: st.BilledMin, FreeMin: st.FreeMin,
		Lost: st.LostAttempts, TimedOut: st.TimedOut, Done: st.Done, Refused: st.Refused, MaxRunning: st.MaxRunning,
		Limit: grid.Plans[t.Plan].Conc, GlobalExcess: w.MaxConcExcess, ConcMinutes: w.ConcViolMin, AuditOK: res.Check.OK, AuditFails: res.Check.Failures}
	if o.Spent > o.Bought {
		o.Overspend = o.Spent - o.Bought
	}
	return o, nil
}

// Table renders a before/after pair for one case.
func Table(a Abuse, tenant string, before, after Outcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ABUSE: %s\n  rules strained: %s\n  tenant: %s   seed: %d\n  fix: %s\n\n", a.Title, a.Rules, tenant, a.Seed, a.Fix)
	row := func(name string, x, y any) { fmt.Fprintf(&b, "  %-52s %14v %14v\n", name, x, y) }
	fmt.Fprintf(&b, "  %-52s %14s %14s\n", "", "BEFORE FIX", "AFTER FIX")
	row("credits the tenant bought", before.Bought, after.Bought)
	row("credits the tenant was charged", before.Spent, after.Spent)
	row("credits spent beyond what it bought (R1)", before.Overspend, after.Overspend)
	row("runs finished / stopped at 3x estimate", fmt.Sprintf("%d/%d", before.Done, before.TimedOut), fmt.Sprintf("%d/%d", after.Done, after.TimedOut))
	row("minutes of grid time used by finished attempts", before.RanMin, after.RanMin)
	row("minutes billed for runs", before.BilledMin, after.BilledMin)
	row("minutes run and never billed (lost attempts)", before.FreeMin, after.FreeMin)
	row("most runs at once, both regions (limit "+fmt.Sprint(before.Limit)+")", before.MaxRunning, after.MaxRunning)
	row("worst concurrency-limit excess, any tenant", before.GlobalExcess, after.GlobalExcess)
	row("tenant-minutes spent above a concurrency limit", before.ConcMinutes, after.ConcMinutes)
	row("end-of-day invariants", okStr(before.AuditOK), okStr(after.AuditOK))
	for _, f := range before.AuditFails {
		fmt.Fprintf(&b, "    before-fix audit: %s\n", f)
	}
	for _, f := range after.AuditFails {
		fmt.Fprintf(&b, "    after-fix audit:  %s\n", f)
	}
	return b.String()
}

func okStr(ok bool) string {
	if ok {
		return "all held"
	}
	return "FAILED"
}
