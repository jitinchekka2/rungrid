// Package grid is the run grid: two regions, each admitting, reserving,
// placing, metering and settling runs against a region-local ledger, joined by
// a link that can be cut. Scheduling and billing meet in region.go.
package grid

import (
	"fmt"

	"rungrid/internal/ledger"
	"rungrid/internal/simclock"
)

type Time = simclock.Time

// ResType is a resource type.
type ResType int8

const (
	Linux ResType = iota
	Windows
	Mac
	Mobile
	NTypes
)

func (t ResType) String() string {
	return [...]string{"Linux+Chrome", "Windows+Edge", "macOS+Safari", "Real mobile"}[t]
}

// Rate is credits per minute for each resource type (assignment table).
var Rate = [NTypes]int64{1, 2, 4, 10}

// BaseSlots is the slot count per region per type at scale 1 (assignment table).
var BaseSlots = [2][NTypes]int{{24, 10, 6, 4}, {16, 6, 2, 0}}

const (
	East int8 = 0
	West int8 = 1
)

func RegionName(r int8) string { return [...]string{"East", "West"}[r] }

// Plan is a subscription plan.
type Plan int8

const (
	Enterprise Plan = iota
	Team
	Free
)

func (p Plan) String() string { return [...]string{"Enterprise", "Team", "Free"}[p] }

// PlanSpec is the assignment's tenant table.
type PlanSpec struct {
	Count      int
	Credits    int64
	Conc       int
	Class      int // 1 high, 2 normal, 3 low (0 is the aging "urgent" class)
	RunsPerDay int
	Projects   int
}

var Plans = [3]PlanSpec{
	Enterprise: {1, 500_000, 30, 1, 6000, 8},
	Team:       {5, 20_000, 8, 2, 400, 3},
	Free:       {50, 500, 2, 3, 20, 1},
}

// Tenant is an organisation. Immutable after BuildWorld.
type Tenant struct {
	ID       int32
	Name     string
	Plan     Plan
	Node     int32 // org budget node
	Projects []*Project
	Home     int8
	Pool     int64 // credits left unallocated at the org level
}

// Project is a budget node under a tenant.
type Project struct {
	Node   int32
	Name   string
	Tenant *Tenant
	Alloc  int64
}

// Policy holds every number the design commits to. The "Fix*" switches exist
// so the abuse hunt can show the same seed before and after.
type Policy struct {
	// HoldFactor multiplies the estimate when reserving at admission. At
	// placement the hold is raised to OverrunCap x estimate (see topUpForStart).
	HoldFactor float64
	// OverrunCap: a run is stopped after OverrunCap x its own estimate. R2 gives
	// way beyond the tolerance we promised (3x); 0 disables the cap.
	OverrunCap float64
	// AgingSec: queued this long, a lower plan is promoted to the urgent class (R3 bends).
	AgingSec Time
	// MaxWaitSec: R4. Waiting this long for capacity means refusal, uncharged.
	MaxWaitSec Time
	// DeadAfter: no heartbeat for this long and the attempt is presumed lost.
	DeadAfter Time
	// MaxAttempts bounds free restarts of one run.
	MaxAttempts int
	// Guard multiplies a run's estimate when deciding whether it can finish before a booking starts.
	Guard float64
	// MaxBacklogPerLimit bounds queued runs per tenant as a multiple of its concurrency limit.
	MaxBacklogPerLimit int

	// FixOverrunCap enforces OverrunCap (abuse 1).
	FixOverrunCap bool
	// FixRestartQuota bills lost attempts beyond a per-tenant free-restart quota (abuse 2).
	FixRestartQuota bool
	// FreeRestartFloor / FreeRestartFrac set that quota: max(floor, frac*runs admitted).
	FreeRestartFloor int
	FreeRestartFrac  float64
	// FixConcSplit splits a tenant's concurrency limit across regions as a lease (abuse 3).
	FixConcSplit bool
}

// DefaultPolicy is the hardened configuration (all fixes on).
func DefaultPolicy() Policy {
	return Policy{
		HoldFactor: 1.0, OverrunCap: 3.0, AgingSec: 480, MaxWaitSec: 600, DeadAfter: 180,
		MaxAttempts: 3, Guard: 1.5, MaxBacklogPerLimit: 400,
		FixOverrunCap: true, FixRestartQuota: true, FreeRestartFloor: 3, FreeRestartFrac: 0.03, FixConcSplit: true,
	}
}

// BaselinePolicy is the system as first written, before the abuse hunt.
func BaselinePolicy() Policy {
	p := DefaultPolicy()
	p.FixOverrunCap, p.FixRestartQuota, p.FixConcSplit = false, false, false
	return p
}

// Faults are the background misbehaviour rates for simulated workers.
type Faults struct {
	PCrash   float64 // attempt's worker dies mid-run
	PStall   float64 // attempt's worker goes silent for a while
	PDup     float64 // completion is reported twice
	PZombie  float64 // a dead worker comes back and reports after being presumed dead
	StallMin Time
	StallMax Time
}

func DefaultFaults() Faults {
	return Faults{PCrash: 0.01, PStall: 0.01, PDup: 0.02, PZombie: 0.5, StallMin: 120, StallMax: 480}
}

// World config.
type Config struct {
	Seed   uint64
	Scale  int
	Policy Policy
	Faults Faults
	// East share of every credit and concurrency split (capacity-proportional).
	EastShare float64
}

// Directory of tenants. Shared read-only by both regions.
type Directory struct {
	Tenants  []*Tenant
	ByID     map[int32]*Tenant
	ByNode   map[int32]*Project
	Capacity [2][NTypes]int // slots after scaling
}

// BuildDirectory creates tenants and projects for the given scale.
func BuildDirectory(scale int) *Directory {
	d := &Directory{ByID: map[int32]*Tenant{}, ByNode: map[int32]*Project{}}
	for r := 0; r < 2; r++ {
		for t := ResType(0); t < NTypes; t++ {
			d.Capacity[r][t] = BaseSlots[r][t] * scale
		}
	}
	var id int32
	nextProj := int32(1_000_000)
	for p := Enterprise; p <= Free; p++ {
		spec := Plans[p]
		for i := 0; i < spec.Count*scale; i++ {
			id++
			t := &Tenant{ID: id, Plan: p, Node: id}
			t.Name = fmt.Sprintf("%s-%03d", p, i+1)
			switch p {
			case Enterprise:
				t.Home = East
			case Team:
				t.Home = int8(i % 2)
			default:
				if i%5 < 3 {
					t.Home = East
				} else {
					t.Home = West
				}
			}
			pool := int64(0)
			if spec.Projects > 1 {
				pool = spec.Credits / 5
			}
			alloc := (spec.Credits - pool) / int64(spec.Projects)
			pool = spec.Credits - alloc*int64(spec.Projects)
			t.Pool = pool
			for k := 0; k < spec.Projects; k++ {
				pr := &Project{Node: nextProj, Tenant: t, Alloc: alloc, Name: fmt.Sprintf("%s/p%d", t.Name, k+1)}
				nextProj++
				t.Projects = append(t.Projects, pr)
				d.ByNode[pr.Node] = pr
			}
			d.Tenants = append(d.Tenants, t)
			d.ByID[t.ID] = t
		}
	}
	return d
}

// --- account helpers -------------------------------------------------------

func lease(node int32, r int8) ledger.Acct {
	return ledger.Acct{Kind: ledger.Lease, Node: node, Region: r}
}
func hold(node int32, r int8) ledger.Acct {
	return ledger.Acct{Kind: ledger.Hold, Node: node, Region: r}
}
func revenue(node int32) ledger.Acct { return ledger.Acct{Kind: ledger.Revenue, Node: node} }
func xfer(node int32) ledger.Acct    { return ledger.Acct{Kind: ledger.Xfer, Node: node} }
func source(node int32) ledger.Acct  { return ledger.Acct{Kind: ledger.Source, Node: node} }
func conc(node int32, r int8) ledger.Acct {
	return ledger.Acct{Kind: ledger.Conc, Node: node, Region: r}
}
func concSrc(node int32) ledger.Acct  { return ledger.Acct{Kind: ledger.ConcSource, Node: node} }
func concXfer(node int32) ledger.Acct { return ledger.Acct{Kind: ledger.ConcXfer, Node: node} }
