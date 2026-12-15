package ledger

import (
	"fmt"
	"sort"
)

const recentN = 256

// Recent returns up to n of the newest entries, newest first (for the UI).
func (l *Ledger) Recent(n int) []Entry {
	if n > recentN {
		n = recentN
	}
	if n > l.nrecent {
		n = l.nrecent
	}
	out := make([]Entry, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, l.recent[(l.nrecent-1-i)%recentN])
	}
	return out
}

// Ledger is one region's ledger. It is single-threaded from the simulator's
// point of view; only the writer goroutine touches Postgres.
type Ledger struct {
	Region  int8
	mem     map[Acct]int64
	out     []Entry
	outRuns []RunEvent
	txn     uint64
	seq     int64
	down    bool
	spool   []Batch // durable local queue used while the database is unreachable
	recent  [recentN]Entry
	nrecent int
	w       *Writer

	// Sink, when there is no database writer (memory-only worlds), receives
	// each batch the writer would have committed. Tests use it as an
	// in-memory database to crash and recover a region.
	Sink func(Batch)

	Posted   int64 // entries posted
	Units    int64 // metered minutes charged and not lost in a crash
	Flushed  int64
	MaxQueue int // largest outbox seen
	MaxSpool int // most entries waiting while the database was unreachable (R6)
}

func New(region int8, w *Writer) *Ledger {
	return &Ledger{Region: region, mem: make(map[Acct]int64, 1<<16), w: w}
}

// Bal is the cached balance of an account.
func (l *Ledger) Bal(a Acct) int64 { return l.mem[a] }

// Post applies a balanced set of legs. It panics if they do not sum to zero:
// that is a bug in the caller, never a runtime condition.
func (l *Ledger) Post(t int64, reason Reason, ref int64, attempt int, tenant int32, units int, legs ...Leg) {
	var sum int64
	for _, g := range legs {
		sum += g.Amt
	}
	if sum != 0 {
		panic(fmt.Sprintf("ledger: unbalanced posting %v legs=%v sum=%d", reason, legs, sum))
	}
	l.txn++
	id := uint64(l.Region)<<56 | l.txn
	for _, g := range legs {
		if g.Amt == 0 {
			continue
		}
		l.mem[g.A] += g.Amt
		why := g.Why
		if why == 0 {
			why = reason
		}
		l.out = append(l.out, Entry{Txn: id, T: int32(t), Region: l.Region, Acct: g.A, Amount: g.Amt,
			Reason: why, Ref: ref, Attempt: int16(attempt), Tenant: tenant, Units: int32(units)})
		l.Posted++
		if g.A.Kind == Revenue && why == Charge {
			l.Units += int64(units)
		}
		l.recent[l.nrecent%recentN] = l.out[len(l.out)-1]
		l.nrecent++
	}
	if n := len(l.out); n > l.MaxQueue {
		l.MaxQueue = n
	}
}

// RunEvent records a lifecycle transition (flushed together with entries).
func (l *Ledger) RunEvent(e RunEvent) {
	e.Region = l.Region
	l.seq++
	e.Seq = l.seq
	l.outRuns = append(l.outRuns, e)
}

// SetDown makes Flush fail (ledger slow/down). Postings keep queueing.
func (l *Ledger) SetDown(d bool) { l.down = d }
func (l *Ledger) Down() bool     { return l.down }

// Pending is the backlog not yet in the database (outbox plus spool).
func (l *Ledger) Pending() (entries, events int) {
	entries, events = len(l.out), len(l.outRuns)
	for _, b := range l.spool {
		entries += len(b.Entries)
		events += len(b.Runs)
	}
	return
}

// Unflushed is a copy of the outbox: postings a crash right now would lose.
// Balance minus these is what would survive in the database (the spool is
// local disk and survives too, so it is not included).
func (l *Ledger) Unflushed() []Entry { return append([]Entry(nil), l.out...) }

// Flush hands the outbox to the writer. It is a no-op while the ledger is down.
func (l *Ledger) Flush() bool {
	if l.down {
		// R6: the grid keeps placing. Postings go to a local durable spool
		// (modelled in memory; it survives Crash) and drain when the database is back.
		if len(l.out) > 0 || len(l.outRuns) > 0 {
			l.spool = append(l.spool, Batch{Entries: l.out, Runs: l.outRuns})
			l.out, l.outRuns = nil, nil
		}
		if n, _ := l.Pending(); n > l.MaxSpool {
			l.MaxSpool = n
		}
		return false
	}
	committing := l.w != nil || l.Sink != nil
	if committing {
		for _, b := range l.spool {
			l.Flushed += int64(len(b.Entries))
			l.commit(b)
		}
	}
	l.spool = nil
	if len(l.out) == 0 && len(l.outRuns) == 0 {
		return true
	}
	l.Flushed += int64(len(l.out))
	if committing {
		l.commit(Batch{Entries: l.out, Runs: l.outRuns})
		l.out = make([]Entry, 0, min(max(len(l.out), 64), 4096))
		l.outRuns = make([]RunEvent, 0, min(max(len(l.outRuns), 64), 4096))
	} else {
		l.out, l.outRuns = l.out[:0], l.outRuns[:0]
	}
	return true
}

func (l *Ledger) commit(b Batch) {
	if l.w != nil {
		l.w.Submit(b)
	} else {
		l.Sink(b)
	}
}

// Crash simulates the process dying: the cache and the unflushed outbox are
// gone. Whatever the writer already accepted is durable.
func (l *Ledger) Crash() (lostEntries int) {
	lostEntries = len(l.out)
	for _, e := range l.out {
		if e.Acct.Kind == Revenue && e.Reason == Charge {
			l.Units -= int64(e.Units)
		}
	}
	// the spool is on local disk: it survives
	l.out, l.outRuns = nil, nil
	l.mem = make(map[Acct]int64, 1<<16)
	return
}

// Load replaces the cache with balances derived from the database.
func (l *Ledger) Load(bal map[Acct]int64, seq int64, txn uint64) {
	l.mem = bal
	l.seq = seq
	l.txn = txn
}

// Snapshot returns a copy of the cached balances (for the checker and UI).
func (l *Ledger) Snapshot() map[Acct]int64 {
	m := make(map[Acct]int64, len(l.mem))
	for k, v := range l.mem {
		m[k] = v
	}
	return m
}

// Accounts lists every account with a cached balance, sorted.
func (l *Ledger) Accounts() []Acct {
	as := make([]Acct, 0, len(l.mem))
	for a := range l.mem {
		as = append(as, a)
	}
	sort.Slice(as, func(i, j int) bool {
		if as[i].Kind != as[j].Kind {
			return as[i].Kind < as[j].Kind
		}
		if as[i].Node != as[j].Node {
			return as[i].Node < as[j].Node
		}
		return as[i].Region < as[j].Region
	})
	return as
}
