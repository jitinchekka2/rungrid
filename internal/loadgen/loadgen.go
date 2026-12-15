// Package loadgen produces the day described in the assignment: 40% of runs in
// the 09:00-12:00 peak, enterprise bursts of 400 runs in one minute, a
// 70/15/10/5 resource mix, durations with a 4 minute median and 18 minute p95,
// and estimates wrong by up to 3x either way. All randomness comes from seeded
// streams named by tenant, so the same seed always gives the same day.
package loadgen

import (
	"math"
	"sort"

	"rungrid/internal/grid"
	"rungrid/internal/simclock"
)

// Profile makes a tenant behave badly (used only by the abuse hunt).
type Profile struct {
	// Lowball: estimate is 1 minute whatever the run really takes; runs last LowballDurSec.
	Lowball       bool
	LowballDurSec int32
	// Crashy: the first attempt of each run takes its host down at 95%.
	Crashy bool
	// Runs overrides RunsPerDay when > 0.
	Runs int
	// Type forces a resource type when TypeSet.
	Type    grid.ResType
	TypeSet bool
	// Burst submits this many runs in the first minute of the day's peak.
	BurstAt   simclock.Time
	BurstSize int
}

// Opts configure a day.
type Opts struct {
	Seed     uint64
	Profiles map[int32]Profile // by tenant id
	Bursts   int               // enterprise bursts per tenant (default 2)
	// OnlyTenants restricts generation to these tenant ids (nil = all).
	OnlyTenants map[int32]bool
}

var typeCum = [4]float64{0.70, 0.85, 0.95, 1.0}

const (
	medianSec = 240.0
	p95Sec    = 1080.0
)

var sigma = math.Log(p95Sec/medianSec) / 1.6449

func pickType(u float64) grid.ResType {
	for i, c := range typeCum {
		if u < c {
			return grid.ResType(i)
		}
	}
	return grid.Mobile
}

// Generate returns the day's arrivals sorted by time, with ids in time order.
func Generate(dir *grid.Directory, o Opts) []grid.Arrival {
	if o.Bursts == 0 {
		o.Bursts = 2
	}
	var out []grid.Arrival
	peakLo, peakHi := simclock.HM(9, 0), simclock.HM(12, 0)
	for _, t := range dir.Tenants {
		if o.OnlyTenants != nil && !o.OnlyTenants[t.ID] {
			continue
		}
		prof := o.Profiles[t.ID]
		spec := grid.Plans[t.Plan]
		n := spec.RunsPerDay
		if prof.Runs > 0 {
			n = prof.Runs
		}
		rng := simclock.NewStream(o.Seed, "load/"+t.Name)
		mk := func(at simclock.Time) grid.Arrival {
			typ := pickType(rng.Float64())
			if prof.TypeSet {
				typ = prof.Type
			}
			dur := medianSec * math.Exp(sigma*rng.NormFloat64())
			dur = math.Max(20, math.Min(5400, dur))
			f := math.Exp((rng.Float64()*2 - 1) * math.Log(3))
			est := int32(math.Ceil(dur * f / 60))
			if est < 1 {
				est = 1
			}
			a := grid.Arrival{T: at, Tenant: t.ID, Type: typ, EstMin: est, DurSec: int32(dur),
				Proj: t.Projects[rng.IntN(len(t.Projects))].Node}
			if prof.Lowball {
				a.EstMin = 1
				a.DurSec = prof.LowballDurSec
			}
			a.Crashy = prof.Crashy
			return a
		}
		bursts := 0
		if t.Plan == grid.Enterprise {
			bursts = o.Bursts
		}
		burstRuns := 0
		for b := 0; b < bursts; b++ {
			// one burst inside the peak, the others anywhere in the day
			var at simclock.Time
			if b == 0 {
				at = peakLo + simclock.Time(rng.IntN(int((peakHi-peakLo)/60)))*60
			} else {
				at = simclock.Time(rng.IntN(1440)) * 60
			}
			for i := 0; i < 400 && burstRuns < n; i++ {
				out = append(out, mk(at+simclock.Time(rng.IntN(60))))
				burstRuns++
			}
		}
		if prof.BurstSize > 0 {
			for i := 0; i < prof.BurstSize; i++ {
				out = append(out, mk(prof.BurstAt+simclock.Time(rng.IntN(60))))
			}
			burstRuns += prof.BurstSize
		}
		rest := n - burstRuns
		peak := int(float64(n)*0.40+0.5) - burstRuns/2 // bursts land half in the peak on average; keep the 40% target on the whole
		if peak < 0 {
			peak = 0
		}
		if peak > rest {
			peak = rest
		}
		for i := 0; i < rest; i++ {
			var at simclock.Time
			if i < peak {
				at = peakLo + simclock.Time(rng.IntN(int(peakHi-peakLo)))
			} else {
				// the other 21 hours
				s := simclock.Time(rng.IntN(int(simclock.Day - (peakHi - peakLo))))
				if s >= peakLo {
					s += peakHi - peakLo
				}
				at = s
			}
			out = append(out, mk(at))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].T != out[j].T {
			return out[i].T < out[j].T
		}
		return out[i].Tenant < out[j].Tenant
	})
	for i := range out {
		out[i].ID = int64(i + 1)
	}
	return out
}
