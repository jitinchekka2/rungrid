package grid

import (
	"context"
	"fmt"
	"sort"

	"rungrid/internal/ledger"
)

// Check is the result of the end-of-day audit.
type Check struct {
	OK       bool
	Passed   []string
	Failures []string
}

func (c *Check) pass(format string, a ...any) { c.Passed = append(c.Passed, fmt.Sprintf(format, a...)) }
func (c *Check) fail(format string, a ...any) {
	c.OK = false
	c.Failures = append(c.Failures, fmt.Sprintf(format, a...))
}

func isCredit(k ledger.AcctKind) bool {
	return k == ledger.Source || k == ledger.Lease || k == ledger.Hold || k == ledger.Revenue || k == ledger.Xfer
}

// Audit proves, from the database, that no credit was created or lost. Call
// after the day has drained. If a region has no database (unit tests) it
// audits the in-memory balances only.
func (w *World) Audit(ctx context.Context) *Check {
	c := &Check{OK: true}
	var derived [2]map[ledger.Acct]int64
	for i, r := range w.Regions {
		r.led.Flush()
		if wr := w.Writers[i]; wr != nil {
			wr.Barrier()
			if err := wr.Err(); err != nil {
				c.fail("writer %s: %v", r.Name, err)
			}
			d, err := wr.Derive(ctx)
			if err != nil {
				c.fail("derive %s: %v", r.Name, err)
			}
			derived[i] = d
			// I1: every posting sums to zero
			var bad int
			if err := wr.Read().QueryRow(ctx, `SELECT count(*) FROM (SELECT txn FROM entries GROUP BY txn HAVING sum(amount)<>0) x`).Scan(&bad); err != nil {
				c.fail("zero-sum query: %v", err)
			} else if bad != 0 {
				c.fail("I1 %s: %d postings do not sum to zero", r.Name, bad)
			} else {
				c.pass("I1 %s: every posting sums to zero", r.Name)
			}
			// I5: the cache equals what the entries derive
			mem := r.led.Snapshot()
			diff := 0
			for k, v := range d {
				if mem[k] != v {
					diff++
				}
			}
			for k, v := range mem {
				if v != 0 && d[k] != v {
					diff++
				}
			}
			if diff != 0 {
				c.fail("I5 %s: %d accounts where cached balance != sum of entries", r.Name, diff)
			} else {
				c.pass("I5 %s: every cached balance equals the sum of its entries (%d accounts)", r.Name, len(d))
			}
		} else {
			derived[i] = r.led.Snapshot()
		}
	}
	// I2: credits conserved across both ledgers
	var credit, concTot int64
	perNode := map[int32]int64{} // credit sum by tenant
	spent := map[int32]int64{}   // revenue by tenant
	bought := map[int32]int64{}
	concXfer := int64(0)
	xf := map[int32]int64{} // in-flight transfer balance by node, summed over both regions
	owner := func(node int32) int32 {
		if p := w.Dir.ByNode[node]; p != nil {
			return p.Tenant.ID
		}
		return node
	}
	for i := 0; i < 2; i++ {
		for a, v := range derived[i] {
			if isCredit(a.Kind) {
				credit += v
				perNode[owner(a.Node)] += v
			} else {
				concTot += v
				perNode[-owner(a.Node)] += v
			}
			switch a.Kind {
			case ledger.Revenue:
				spent[owner(a.Node)] += v
			case ledger.Source:
				bought[owner(a.Node)] -= v
			case ledger.Xfer:
				xf[a.Node] += v
			case ledger.ConcXfer:
				concXfer += v
			}
		}
	}
	for node, v := range xf {
		if v != 0 {
			c.fail("I2 transfer account %d not empty: %d (credit left in flight)", node, v)
		}
	}
	if credit != 0 {
		c.fail("I2 credits created or lost: global sum = %d", credit)
	} else {
		c.pass("I2 credits conserved: purchased = spent + held + in leases across both regions (global sum 0)")
	}
	if concTot != 0 || concXfer != 0 {
		c.fail("I4 concurrency allowance not conserved (sum %d, in flight %d)", concTot, concXfer)
	} else {
		c.pass("I4 concurrency allowance conserved across regions")
	}
	badTenant := 0
	var maxOver int64
	var overTenant string
	for _, t := range w.Dir.Tenants {
		if perNode[t.ID] != 0 {
			badTenant++
		}
		if over := spent[t.ID] - bought[t.ID]; over > 0 {
			if over > maxOver {
				maxOver, overTenant = over, t.Name
			}
		}
	}
	if badTenant != 0 {
		c.fail("I3 %d tenants whose own credits do not net to zero", badTenant)
	} else {
		c.pass("I3 every tenant's credits net to zero across its budgets and both regions")
	}
	if maxOver > 0 {
		c.fail("R1 overspend: %s spent %d more than it bought", overTenant, maxOver)
	} else {
		c.pass("R1 no tenant spent more than it bought (max overspend 0)")
	}
	// I6: drained. Checked per account: a sum over all holds could hide a
	// negative hold in one project behind a positive one in another.
	var openHold int64
	openAccts := 0
	for i := 0; i < 2; i++ {
		for a, v := range derived[i] {
			if a.Kind == ledger.Hold && v != 0 {
				openHold += v
				openAccts++
			}
		}
	}
	if openAccts != 0 || !w.Drained() {
		c.fail("I6 not drained: %d hold accounts not zero (net %d)", openAccts, openHold)
	} else {
		c.pass("I6 every hold settled or released: open holds 0")
	}
	// metered minutes agree between memory counters and the database
	var memMin, dbMin int64
	for i, r := range w.Regions {
		memMin += r.led.Units
		if wr := w.Writers[i]; wr != nil {
			var m int64
			if err := wr.Read().QueryRow(ctx, `SELECT coalesce(sum(units),0) FROM entries WHERE kind=$1 AND reason=$2`, int16(ledger.Revenue), int16(ledger.Charge)).Scan(&m); err == nil {
				dbMin += m
			}
		}
	}
	if w.Writers[0] != nil {
		if memMin != dbMin {
			c.fail("R5 billed minutes: metered %d vs ledger %d", memMin, dbMin)
		} else {
			c.pass("R5 billed minutes in the ledger equal minutes the regions metered (%d)", dbMin)
		}
	}
	// R4: nobody waited past the promise to start (platform wait; tenant's own limit excluded)
	var maxWait Time
	for _, r := range w.Regions {
		if r.Stats.WaitMax > maxWait {
			maxWait = r.Stats.WaitMax
		}
	}
	if maxWait > w.Cfg.Policy.MaxWaitSec+120 {
		c.fail("R4 a run waited %ds for capacity (promise %ds)", maxWait, w.Cfg.Policy.MaxWaitSec)
	} else {
		c.pass("R4 longest wait for capacity before start: %ds (promise %ds)", maxWait, w.Cfg.Policy.MaxWaitSec)
	}
	// R9: bookings delivered
	short := 0
	for _, b := range w.Bookings {
		short += b.Short
	}
	if short != 0 {
		c.fail("R9 %d booked slots were not free at window start", short)
	} else {
		c.pass("R9 every booked slot was free at its window start (%d bookings)", len(w.Bookings))
	}
	if w.MaxConcExcess > 0 {
		c.fail("concurrency limit exceeded by up to %d runs (tenant total across regions)", w.MaxConcExcess)
	} else {
		c.pass("concurrency limit never exceeded across both regions")
	}
	sort.Strings(c.Failures)
	return c
}
