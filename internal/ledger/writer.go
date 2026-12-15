package ledger

import (
	"context"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5"
)

// Batch is one group commit.
type Batch struct {
	Entries []Entry
	Runs    []RunEvent
}

// Writer is the asynchronous group-commit goroutine for one region's database.
type Writer struct {
	conn  *pgx.Conn
	rconn *pgx.Conn
	ch    chan Batch
	wg    sync.WaitGroup
	idle  sync.WaitGroup
	err   error
	mu    sync.Mutex

	Rows    int64
	Commits int64
}

var schema = fmt.Sprintf(`
DROP TABLE IF EXISTS entries; DROP TABLE IF EXISTS run_events; DROP TABLE IF EXISTS incarnations;
CREATE UNLOGGED TABLE entries (
  txn bigint NOT NULL, t int NOT NULL, region smallint NOT NULL,
  kind smallint NOT NULL, node int NOT NULL, acct_region smallint NOT NULL,
  amount bigint NOT NULL, reason smallint NOT NULL, ref bigint NOT NULL,
  attempt smallint NOT NULL, tenant int NOT NULL, units int NOT NULL);
CREATE UNLOGGED TABLE run_events (
  run bigint NOT NULL, t int NOT NULL, region smallint NOT NULL, state smallint NOT NULL,
  attempt smallint NOT NULL, tenant int NOT NULL, node int NOT NULL, note int NOT NULL,
  typ smallint NOT NULL, est int NOT NULL, hold bigint NOT NULL, slot int NOT NULL, seq bigint NOT NULL,
  epoch int NOT NULL, free boolean NOT NULL);
-- One row per restart of a region's service. Written synchronously before the
-- region comes back, so an incarnation number is never handed out twice.
CREATE TABLE incarnations (region smallint NOT NULL, n int NOT NULL, PRIMARY KEY (region, n));
-- R5 at the database: one charge per (run, attempt), whatever the application does.
CREATE UNIQUE INDEX entries_charge_once ON entries (ref, attempt) WHERE reason = %d AND kind = %d;
`, int(Charge), int(Revenue))

// Indexes serve balance derivation, statements and recovery.
const indexes = `
CREATE INDEX IF NOT EXISTS entries_acct ON entries (kind, node, acct_region) INCLUDE (amount);
CREATE INDEX IF NOT EXISTS entries_ref ON entries (ref);
CREATE INDEX IF NOT EXISTS entries_tenant_t ON entries (tenant, t);
CREATE INDEX IF NOT EXISTS run_events_run ON run_events (run, seq);
`

// NewWriter connects, (re)creates the schema when reset is true, and starts the writer.
func NewWriter(ctx context.Context, dsn string, reset bool) (*Writer, error) {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if reset {
		if _, err := c.Exec(ctx, schema); err != nil {
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	rc, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	w := &Writer{conn: c, rconn: rc, ch: make(chan Batch, 256)}
	w.wg.Add(1)
	go w.loop(ctx)
	return w, nil
}

// Read returns the read-side connection; call Barrier first. Single-threaded use only.
func (w *Writer) Read() *pgx.Conn { w.Barrier(); return w.rconn }

// CreateIndexes builds the read-side indexes (after the day for the big run).
func (w *Writer) CreateIndexes(ctx context.Context) error {
	w.Barrier()
	_, err := w.rconn.Exec(ctx, indexes)
	return err
}

func (w *Writer) Submit(b Batch) {
	w.idle.Add(1)
	w.ch <- b
}

// Barrier blocks until everything submitted so far is committed.
func (w *Writer) Barrier() { w.idle.Wait() }

func (w *Writer) Err() error { w.mu.Lock(); defer w.mu.Unlock(); return w.err }

func (w *Writer) Close() {
	w.Barrier()
	close(w.ch)
	w.wg.Wait()
	w.conn.Close(context.Background())
	w.rconn.Close(context.Background())
}

func (w *Writer) loop(ctx context.Context) {
	defer w.wg.Done()
	for b := range w.ch {
		if w.Err() == nil {
			if err := w.write(ctx, b); err != nil {
				w.mu.Lock()
				w.err = err
				w.mu.Unlock()
			}
		}
		w.idle.Done()
	}
}

type entrySrc struct {
	rows []Entry
	i    int
}

func (s *entrySrc) Next() bool { s.i++; return s.i <= len(s.rows) }
func (s *entrySrc) Values() ([]any, error) {
	e := &s.rows[s.i-1]
	return []any{int64(e.Txn), e.T, int16(e.Region), int16(e.Acct.Kind), e.Acct.Node, int16(e.Acct.Region),
		e.Amount, int16(e.Reason), e.Ref, e.Attempt, e.Tenant, e.Units}, nil
}
func (s *entrySrc) Err() error { return nil }

type runSrc struct {
	rows []RunEvent
	i    int
}

func (s *runSrc) Next() bool { s.i++; return s.i <= len(s.rows) }
func (s *runSrc) Values() ([]any, error) {
	e := &s.rows[s.i-1]
	return []any{e.Run, e.T, int16(e.Region), int16(e.State), e.Attempt, e.Tenant, e.Node, e.Note, int16(e.Typ), e.Est, e.Hold, e.Slot, e.Seq, e.Epoch, e.Free}, nil
}
func (s *runSrc) Err() error { return nil }

func (w *Writer) write(ctx context.Context, b Batch) error {
	tx, err := w.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if len(b.Entries) > 0 {
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"entries"},
			[]string{"txn", "t", "region", "kind", "node", "acct_region", "amount", "reason", "ref", "attempt", "tenant", "units"},
			&entrySrc{rows: b.Entries}); err != nil {
			return err
		}
	}
	if len(b.Runs) > 0 {
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"run_events"},
			[]string{"run", "t", "region", "state", "attempt", "tenant", "node", "note", "typ", "est", "hold", "slot", "seq", "epoch", "free"},
			&runSrc{rows: b.Runs}); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	w.Rows += int64(len(b.Entries) + len(b.Runs))
	w.Commits++
	return nil
}

// Derive reads balances for every account from the entries (the audit path).
func (w *Writer) Derive(ctx context.Context) (map[Acct]int64, error) {
	w.Barrier()
	rows, err := w.rconn.Query(ctx, `SELECT kind, node, acct_region, sum(amount) FROM entries GROUP BY 1,2,3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[Acct]int64{}
	for rows.Next() {
		var k, r int16
		var n int32
		var s int64
		if err := rows.Scan(&k, &n, &r, &s); err != nil {
			return nil, err
		}
		m[Acct{Kind: AcctKind(k), Node: n, Region: int8(r)}] = s
	}
	return m, rows.Err()
}
