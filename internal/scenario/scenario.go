// Package scenario wires a seeded day: tenants, load, bookings, and the
// failures injected into it. A Spec plus a seed fully determines the run.
package scenario

import (
	"context"
	"fmt"
	"time"

	"rungrid/internal/grid"
	"rungrid/internal/ledger"
	"rungrid/internal/loadgen"
	"rungrid/internal/simclock"
)

const (
	EastDSN = "postgres://rungrid:rungrid@localhost:5433/east?sslmode=disable"
	WestDSN = "postgres://rungrid:rungrid@localhost:5434/west?sslmode=disable"
)

// Spec describes one simulated day.
type Spec struct {
	Name   string
	Seed   uint64
	Scale  int
	Policy grid.Policy
	Faults grid.Faults
	// Chaos injects the day's failures (partition, kills, ledger outage).
	Chaos bool
	// PartitionMin is the length of the 10:30 partition in minutes (default 10).
	PartitionMin int
	Profiles     map[int32]loadgen.Profile
	OnlyTenants  map[int32]bool
	// NoBookings skips the enterprise macOS booking.
	NoBookings bool
	// KeepIndexesLate builds read indexes after the day (large day).
	NoDB bool
	// Until is how long arrivals continue; the clock then drains (default 24h).
	Until simclock.Time
}

// Defaults fills zero values.
func (s *Spec) Defaults() {
	if s.Scale == 0 {
		s.Scale = 1
	}
	if s.Policy.HoldFactor == 0 {
		s.Policy = grid.DefaultPolicy()
	}
	if s.Faults.StallMax == 0 {
		s.Faults = grid.DefaultFaults()
	}
	if s.PartitionMin == 0 {
		s.PartitionMin = 10
	}
	if s.Until == 0 {
		s.Until = simclock.Day
	}
}

// Writers opens (and resets) the two regional databases.
func Writers(ctx context.Context) ([2]*ledger.Writer, error) {
	var ws [2]*ledger.Writer
	var err error
	if ws[0], err = ledger.NewWriter(ctx, EastDSN, true); err != nil {
		return ws, fmt.Errorf("east db: %w (is `docker compose up -d` running?)", err)
	}
	if ws[1], err = ledger.NewWriter(ctx, WestDSN, true); err != nil {
		return ws, fmt.Errorf("west db: %w", err)
	}
	return ws, nil
}

// Build creates the world, feeds the day and schedules the failures. It does
// not run the clock.
func Build(ctx context.Context, s Spec, ws [2]*ledger.Writer) *grid.World {
	s.Defaults()
	cfg := grid.Config{Seed: s.Seed, Scale: s.Scale, Policy: s.Policy, Faults: s.Faults}
	w := grid.NewWorld(ctx, cfg, ws)
	arr := loadgen.Generate(w.Dir, loadgen.Opts{Seed: s.Seed, Profiles: s.Profiles, OnlyTenants: s.OnlyTenants})
	w.Feed(arr)
	w.Start()
	east := w.Regions[grid.East]
	if !s.NoBookings {
		for _, t := range w.Dir.Tenants {
			if t.Plan != grid.Enterprise || (s.OnlyTenants != nil && !s.OnlyTenants[t.ID]) {
				continue
			}
			if _, ref := east.CreateBooking(t, t.Projects[0], grid.Mac, 6, simclock.HM(9, 0), simclock.HM(10, 0)); ref != grid.Accepted {
				panic(fmt.Sprintf("booking refused for %s: %v", t.Name, ref))
			}
		}
	}
	if s.Chaos {
		part := simclock.Time(s.PartitionMin) * simclock.Minute
		w.Clock.At(simclock.HM(10, 30), func() { w.Partition(true) })
		w.Clock.At(simclock.HM(10, 30)+part, func() { w.Partition(false) })
		kills := 8 * s.Scale
		w.Clock.At(simclock.HM(11, 5), func() { w.KillWorkers(grid.East, kills); w.KillWorkers(grid.West, kills) })
		w.Clock.At(simclock.HM(13, 0), func() { w.KillRegion(grid.East, 6*simclock.Minute) })
		w.Clock.At(simclock.HM(14, 0), func() { w.SetLedgerDown(grid.West, true) })
		w.Clock.At(simclock.HM(14, 5), func() { w.KillRegion(grid.West, 2*simclock.Minute) })
		w.Clock.At(simclock.HM(14, 15), func() { w.SetLedgerDown(grid.West, false) })
	}
	return w
}

// Result summarises a finished day.
type Result struct {
	Wall      time.Duration
	SimEnd    simclock.Time
	Runs      int64
	Check     *grid.Check
	DrainedAt simclock.Time
}

// Run runs arrivals to the end of the day, then drains, then audits.
func Run(ctx context.Context, w *grid.World, s Spec) Result {
	s.Defaults()
	t0 := time.Now()
	w.Clock.RunUntil(s.Until)
	// drain: no more arrivals; let queues finish (bounded)
	limit := s.Until + 8*simclock.Hour
	for w.Clock.Now() < limit && !w.Drained() {
		w.Clock.RunUntil(w.Clock.Now() + 5*simclock.Minute)
	}
	for _, r := range w.Regions {
		r.Ledger().SetDown(false)
		r.Ledger().Flush()
	}
	res := Result{Wall: time.Since(t0), SimEnd: w.Clock.Now(), Runs: w.Total, DrainedAt: w.Clock.Now()}
	res.Check = w.Audit(ctx)
	return res
}
