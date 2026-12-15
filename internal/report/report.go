// Package report turns the ledger into what a finance reader wants: one
// tenant's end-of-day statement, and the movement log behind it. It reads only
// from the two regional databases; nothing here uses simulator memory.
package report

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"rungrid/internal/grid"
	"rungrid/internal/ledger"
)

type usage struct {
	runs, minutes, credits int64
}

type moveRow struct {
	t      int32
	region int16
	txn    int64
	kind   int16
	node   int32
	areg   int16
	amount int64
	reason int16
	ref    int64
	units  int32
}

func fmtClock(t int64) string {
	d, s := t/86400, t%86400
	if d > 0 {
		return fmt.Sprintf("day+%d %02d:%02d:%02d", d, s/3600, s%3600/60, s%60)
	}
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s%3600/60, s%60)
}

// neg shows a deduction, or plain 0 when there is none.
func neg(n int64) string {
	if n == 0 {
		return "0"
	}
	return "-" + comma(n)
}

func comma(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprint(n)
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

// Statement writes statement-<tenant>.md, runs-<tenant>.csv and ledger-<tenant>.csv
// into dir and returns the markdown.
func Statement(ctx context.Context, w *grid.World, tenant *grid.Tenant, seed uint64, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var moves []moveRow
	byType := map[int16]*usage{}
	book := usage{}
	final := map[int16]int64{}
	refused := map[int32]int64{}
	var lostAttempts, lostMin, preempted, preMin int64
	type runLine struct {
		run                  int64
		region               int16
		first, last          int32
		state, attempts, typ int16
		minutes, credits     int64
	}
	var lines []runLine
	for reg := 0; reg < 2; reg++ {
		wr := w.Writers[reg]
		if wr == nil {
			return "", fmt.Errorf("statement needs the databases")
		}
		wr.Barrier()
		c := wr.Read()
		rows, err := c.Query(ctx, `SELECT t,region,txn,kind,node,acct_region,amount,reason,ref,units FROM entries WHERE tenant=$1 ORDER BY t, txn, kind, node`, tenant.ID)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var m moveRow
			if err := rows.Scan(&m.t, &m.region, &m.txn, &m.kind, &m.node, &m.areg, &m.amount, &m.reason, &m.ref, &m.units); err != nil {
				return "", err
			}
			moves = append(moves, m)
		}
		rows.Close()

		rows, err = c.Query(ctx, `SELECT re.typ, count(DISTINCT e.ref), sum(e.units), sum(e.amount)
		  FROM entries e JOIN (SELECT DISTINCT ON (run) run, typ FROM run_events WHERE tenant=$1 AND run>0 ORDER BY run, seq) re ON re.run=e.ref
		  WHERE e.tenant=$1 AND e.kind=$2 AND e.reason=$3 GROUP BY re.typ`, tenant.ID, int16(ledger.Revenue), int16(ledger.Charge))
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var typ int16
			var n, mins, cr int64
			if err := rows.Scan(&typ, &n, &mins, &cr); err != nil {
				return "", err
			}
			u := byType[typ]
			if u == nil {
				u = &usage{}
				byType[typ] = u
			}
			u.runs += n
			u.minutes += mins
			u.credits += cr
		}
		rows.Close()
		var bn, bm, bc int64
		if err := c.QueryRow(ctx, `SELECT count(*), coalesce(sum(units),0), coalesce(sum(amount),0) FROM entries WHERE tenant=$1 AND kind=$2 AND reason=$3`,
			tenant.ID, int16(ledger.Revenue), int16(ledger.BookCharge)).Scan(&bn, &bm, &bc); err != nil {
			return "", err
		}
		book.runs += bn
		book.minutes += bm
		book.credits += bc

		rows, err = c.Query(ctx, `SELECT state, count(*) FROM (SELECT DISTINCT ON (run) run, state FROM run_events WHERE tenant=$1 AND run>0 ORDER BY run, seq DESC) x GROUP BY state`, tenant.ID)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var st int16
			var n int64
			rows.Scan(&st, &n)
			final[st] += n
		}
		rows.Close()
		rows, err = c.Query(ctx, `SELECT note, count(*) FROM (SELECT DISTINCT ON (run) run, state, note FROM run_events WHERE tenant=$1 AND run>0 ORDER BY run, seq DESC) x WHERE state=$2 GROUP BY note`, tenant.ID, int16(ledger.RRefused))
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var nt int32
			var n int64
			rows.Scan(&nt, &n)
			refused[nt] += n
		}
		rows.Close()
		var a, m, p, pm int64
		c.QueryRow(ctx, `SELECT count(*), coalesce(sum(note),0) FROM run_events WHERE tenant=$1 AND state=$2`, tenant.ID, int16(ledger.RLost)).Scan(&a, &m)
		c.QueryRow(ctx, `SELECT count(*), coalesce(sum(note),0) FROM run_events WHERE tenant=$1 AND state=$2`, tenant.ID, int16(ledger.RPreempted)).Scan(&p, &pm)
		lostAttempts += a
		lostMin += m
		preempted += p
		preMin += pm
		rows, err = c.Query(ctx, `SELECT x.run, x.first_t, x.last_t, x.state, x.attempts, x.typ, coalesce(c.units,0), coalesce(c.amount,0) FROM (
		   SELECT run, min(t) first_t, max(t) last_t, (array_agg(state ORDER BY seq DESC))[1] state, max(attempt) attempts, max(typ) typ
		   FROM run_events WHERE tenant=$1 AND run>0 GROUP BY run) x
		  LEFT JOIN (SELECT ref, sum(units) units, sum(amount) amount FROM entries WHERE tenant=$1 AND kind=$2 AND reason=$3 GROUP BY ref) c ON c.ref=x.run
		  ORDER BY x.first_t, x.run`, tenant.ID, int16(ledger.Revenue), int16(ledger.Charge))
		if err != nil {
			return "", err
		}
		for rows.Next() {
			l := runLine{region: int16(reg)}
			if err := rows.Scan(&l.run, &l.first, &l.last, &l.state, &l.attempts, &l.typ, &l.minutes, &l.credits); err != nil {
				return "", err
			}
			lines = append(lines, l)
		}
		rows.Close()
	}

	var purchased, runCredits, avail, held int64
	for _, m := range moves {
		switch ledger.AcctKind(m.kind) {
		case ledger.Source:
			purchased -= m.amount
		case ledger.Lease:
			avail += m.amount
		case ledger.Hold:
			held += m.amount
		}
	}
	for _, u := range byType {
		runCredits += u.credits
	}
	closing := purchased - runCredits - book.credits

	// --- movement log CSV, with the running "credits not yet used" figure
	sort.SliceStable(moves, func(i, j int) bool {
		if moves[i].t != moves[j].t {
			return moves[i].t < moves[j].t
		}
		if moves[i].region != moves[j].region {
			return moves[i].region < moves[j].region
		}
		return moves[i].txn < moves[j].txn
	})
	lf, err := os.Create(filepath.Join(dir, "ledger-"+tenant.Name+"-full.csv"))
	if err != nil {
		return "", err
	}
	cw := csv.NewWriter(lf)
	cw.Write([]string{"time", "region", "posting", "what happened", "account", "run_or_booking", "minutes", "credits", "credits_not_yet_used_after"})
	unused := int64(0)
	for _, m := range moves {
		if ledger.AcctKind(m.kind) == ledger.Source {
			unused -= m.amount
		}
		if ledger.AcctKind(m.kind) == ledger.Revenue {
			unused -= m.amount
		}
		ref := ""
		if m.ref > 0 {
			ref = fmt.Sprintf("run %d", m.ref)
		} else if m.ref < 0 {
			ref = fmt.Sprintf("booking %d", -m.ref)
		}
		acct := ledger.AcctKind(m.kind).String()
		if k := ledger.AcctKind(m.kind); k == ledger.Lease || k == ledger.Hold {
			acct += " " + grid.RegionName(int8(m.areg))
		}
		node := ""
		if p := w.Dir.ByNode[m.node]; p != nil {
			node = " " + p.Name
		}
		cw.Write([]string{fmtClock(int64(m.t)), grid.RegionName(int8(m.region)), fmt.Sprint(m.txn & (1<<56 - 1)),
			ledger.Reason(m.reason).Describe(), acct + node, ref, fmt.Sprint(m.units), fmt.Sprint(m.amount), fmt.Sprint(unused)})
	}
	cw.Flush()
	lf.Close()

	// --- finance view: purchases and charges only, with a running balance
	typOf := map[int64]int16{}
	for _, l := range lines {
		typOf[l.run] = l.typ
	}
	ff, err := os.Create(filepath.Join(dir, "ledger-"+tenant.Name+".csv"))
	if err != nil {
		return "", err
	}
	fw := csv.NewWriter(ff)
	fw.Write([]string{"time", "description", "run_or_booking", "resource", "minutes", "credits_per_minute", "credits", "balance_after"})
	run := int64(0)
	for _, m := range moves {
		k := ledger.AcctKind(m.kind)
		switch {
		case k == ledger.Source && ledger.Reason(m.reason) == ledger.Purchase:
			run += -m.amount
			fw.Write([]string{fmtClock(int64(m.t)), "Credits purchased (" + grid.RegionName(int8(m.region)) + " region allowance)", "", "", "", "", fmt.Sprint(-m.amount), fmt.Sprint(run)})
		case k == ledger.Revenue && ledger.Reason(m.reason) == ledger.Charge && m.amount != 0:
			run -= m.amount
			typ := typOf[m.ref]
			fw.Write([]string{fmtClock(int64(m.t)), "Test run charged", fmt.Sprintf("run %d", m.ref), grid.ResType(typ).String(), fmt.Sprint(m.units), fmt.Sprint(grid.Rate[typ]), fmt.Sprint(-m.amount), fmt.Sprint(run)})
		case k == ledger.Revenue && ledger.Reason(m.reason) == ledger.BookCharge:
			run -= m.amount
			fw.Write([]string{fmtClock(int64(m.t)), "Slot booking charged (whole window)", fmt.Sprintf("booking %d", -m.ref), "", fmt.Sprint(m.units) + " slot-min", "", fmt.Sprint(-m.amount), fmt.Sprint(run)})
		}
	}
	fw.Flush()
	ff.Close()

	// --- per-run CSV
	rf, err := os.Create(filepath.Join(dir, "runs-"+tenant.Name+".csv"))
	if err != nil {
		return "", err
	}
	rw := csv.NewWriter(rf)
	rw.Write([]string{"run", "region", "resource", "first_seen", "last_event", "outcome", "attempts", "minutes_billed", "credits_per_minute", "credits_charged"})
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].first < lines[j].first })
	for _, l := range lines {
		rw.Write([]string{fmt.Sprint(l.run), grid.RegionName(int8(l.region)), grid.ResType(l.typ).String(), fmtClock(int64(l.first)), fmtClock(int64(l.last)),
			outcomeName(ledger.RunState(l.state)), fmt.Sprint(l.attempts), fmt.Sprint(l.minutes), fmt.Sprint(grid.Rate[l.typ]), fmt.Sprint(l.credits)})
	}
	rw.Flush()
	rf.Close()

	// --- statement markdown
	var b strings.Builder
	fmt.Fprintf(&b, "# Credit statement: %s\n\n", tenant.Name)
	fmt.Fprintf(&b, "**Plan:** %s  \n**Period:** one simulated day, 00:00 to end of day  \n**Seed:** %d (the same seed reproduces this statement exactly)  \n\n", tenant.Plan, seed)
	fmt.Fprintf(&b, "## Summary\n\n| | Credits |\n|---|---:|\n")
	fmt.Fprintf(&b, "| Credits at start of day | %s |\n", comma(purchased))
	fmt.Fprintf(&b, "| Used by test runs | %s |\n", neg(runCredits))
	fmt.Fprintf(&b, "| Used by slot bookings | %s |\n", neg(book.credits))
	fmt.Fprintf(&b, "| **Credits at end of day** | **%s** |\n", comma(closing))
	fmt.Fprintf(&b, "| Credits still reserved for unfinished runs | %s |\n\n", comma(held))
	ok := "yes"
	if closing != avail+held {
		ok = "NO: investigate"
	}
	fmt.Fprintf(&b, "Check: start of day minus used equals what is available at end of day: **%s** (%s available + %s reserved, derived from %s ledger lines).\n\n", ok, comma(avail), comma(held), comma(int64(len(moves))))
	fmt.Fprintf(&b, "## What you used\n\n| Resource | Runs charged | Minutes billed | Credits per minute | Credits |\n|---|---:|---:|---:|---:|\n")
	for t := int16(0); t < int16(grid.NTypes); t++ {
		if u := byType[t]; u != nil {
			fmt.Fprintf(&b, "| %s | %s | %s | %d | %s |\n", grid.ResType(t), comma(u.runs), comma(u.minutes), grid.Rate[t], comma(u.credits))
		}
	}
	if book.credits > 0 {
		fmt.Fprintf(&b, "| Slot booking (whole window, used or idle) | %d | %s slot-minutes | per slot rate | %s |\n", book.runs, comma(book.minutes), comma(book.credits))
	}
	fmt.Fprintf(&b, "| **Total** | | | | **%s** |\n\n", comma(runCredits+book.credits))
	fmt.Fprintf(&b, "Every run is billed for the minutes it actually ran, measured by us, rounded **up** to a whole minute per run, at the rate above. A booking is billed for its whole window.\n\n")
	fmt.Fprintf(&b, "## Your runs\n\n| Outcome | Runs |\n|---|---:|\n")
	fmt.Fprintf(&b, "| Finished and billed | %s |\n", comma(final[int16(ledger.RDone)]))
	reasons := []int32{}
	for k := range refused {
		reasons = append(reasons, k)
	}
	sort.Slice(reasons, func(i, j int) bool { return reasons[i] < reasons[j] })
	for _, k := range reasons {
		fmt.Fprintf(&b, "| Not started, **not charged**: %s | %s |\n", grid.Refusal(k), comma(refused[k]))
	}
	if n := final[int16(ledger.RFailed)]; n > 0 {
		fmt.Fprintf(&b, "| Failed after repeated losses on our side, **not charged** | %s |\n", comma(n))
	}
	fmt.Fprintf(&b, "\n## What we did not charge you for\n\n")
	fmt.Fprintf(&b, "- **%s** attempts were lost on our side (a worker stopped responding) and re-run. The first attempt's **%s minutes** were not charged.\n", comma(lostAttempts), comma(lostMin))
	fmt.Fprintf(&b, "- **%s** attempts were pre-empted to free a slot for a booking and re-run. **%s minutes** were not charged.\n", comma(preempted), comma(preMin))
	fmt.Fprintf(&b, "- Credits reserved while a run waited or ran, and then not needed, were returned in full. Nothing is charged for time spent waiting.\n\n")
	fmt.Fprintf(&b, "## Files behind this statement\n\n- `runs-%s.csv`: one line per run (resource, minutes, credits).\n- `ledger-%s.csv`: every purchase and charge in time order with the balance after each. The last balance is the end-of-day figure above.\n- `ledger-%s-full.csv`: every credit movement, including holds and moves between the East and West allowances, as paired lines that cancel out. Holds and moves do not change what you have; only purchases and charges do. This is the audit trail.\n", tenant.Name, tenant.Name, tenant.Name)
	md := b.String()
	if err := os.WriteFile(filepath.Join(dir, "statement-"+tenant.Name+".md"), []byte(md), 0o644); err != nil {
		return "", err
	}
	return md, nil
}

func outcomeName(s ledger.RunState) string {
	switch s {
	case ledger.RDone:
		return "finished"
	case ledger.RRefused:
		return "refused, not charged"
	case ledger.RFailed:
		return "failed, not charged"
	}
	return s.String()
}
