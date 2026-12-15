package report

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"rungrid/internal/grid"
)

type q struct {
	name, why, sql string
	args           []any
}

// Explain runs EXPLAIN (ANALYZE, BUFFERS) on the three heaviest queries against
// the East database after the day, with the read-side indexes in place, and
// writes the plans to explain-scale<N>.txt.
func Explain(ctx context.Context, w *grid.World, dir string, scale int) error {
	wr := w.Writers[0]
	if wr == nil {
		return fmt.Errorf("needs the database")
	}
	if err := wr.CreateIndexes(ctx); err != nil {
		return err
	}
	c := wr.Read()
	if _, err := c.Exec(ctx, "ANALYZE entries; ANALYZE run_events"); err != nil {
		return err
	}
	var tenant int32 = 1
	queries := []q{
		{"Q1 balance of every account, derived from the entries", "the audit after every day and the first step of crash recovery; reads the whole ledger",
			`SELECT kind, node, acct_region, sum(amount) FROM entries GROUP BY 1,2,3`, nil},
		{"Q2 one tenant's ledger lines (the statement)", "what finance reads; Enterprise-001 is the heaviest tenant type (about 32,000 ledger lines of 4.2 million)",
			`SELECT t, region, txn, kind, node, acct_region, amount, reason, ref, units FROM entries WHERE tenant=$1 ORDER BY t, txn, kind, node`, []any{tenant}},
		{"Q3 latest state of every live run (crash recovery)", "rebuilds a region's queue, running set and bookings after the service dies",
			`SELECT run,t,state,attempt,tenant,node,typ,est,hold,slot,epoch FROM (
			   SELECT DISTINCT ON (run) run,t,state,attempt,tenant,node,typ,est,hold,slot,epoch FROM run_events WHERE region=0 ORDER BY run, seq DESC) x
			 WHERE state IN (2,3,10)`, nil},
	}
	var b strings.Builder
	fmt.Fprintf(&b, "EXPLAIN (ANALYZE, BUFFERS) on the East database after the scale-%d day (Postgres 16, read-side indexes built, ANALYZE run).\n\n", scale)
	var n, nr int64
	c.QueryRow(ctx, "SELECT count(*) FROM entries").Scan(&n)
	c.QueryRow(ctx, "SELECT count(*) FROM run_events").Scan(&nr)
	fmt.Fprintf(&b, "entries: %d rows, run_events: %d rows\n\n", n, nr)
	for _, qq := range queries {
		fmt.Fprintf(&b, "== %s\n   (%s)\n\n%s\n\n", qq.name, qq.why, strings.TrimSpace(qq.sql))
		rows, err := c.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+qq.sql, qq.args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var line string
			rows.Scan(&line)
			fmt.Fprintln(&b, "  "+line)
		}
		rows.Close()
		b.WriteString("\n")
	}
	os.MkdirAll(dir, 0o755)
	return os.WriteFile(filepath.Join(dir, fmt.Sprintf("explain-scale%d.txt", scale)), []byte(b.String()), 0o644)
}
