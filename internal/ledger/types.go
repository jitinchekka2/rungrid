// Package ledger is the credit ledger: an append-only, double-entry record.
// Every posting sums to zero; a balance is nothing but the sum of its entries.
// The in-memory balance map is a cache that the invariant checker re-derives
// from Postgres after every simulated day.
package ledger

// AcctKind is the kind of account an entry touches.
type AcctKind int8

const (
	// Source is where credits enter the system (a tenant's purchase). Its
	// balance is minus the credits ever granted.
	Source AcctKind = iota + 1
	// Lease is the spendable balance a region may use for a budget node.
	Lease
	// Hold is credits reserved for a run or booking, not yet charged.
	Hold
	// Revenue is credits charged for metered minutes (or booked slot time).
	Revenue
	// Xfer is the in-flight account used when credits move between regions.
	Xfer
	// Conc* mirror Source/Lease/Xfer for the concurrency allowance (units are
	// runs, not credits); kept in the same ledger so it survives a crash.
	ConcSource
	Conc
	ConcXfer
)

func (k AcctKind) String() string {
	switch k {
	case Source:
		return "SOURCE"
	case Lease:
		return "LEASE"
	case Hold:
		return "HOLD"
	case Revenue:
		return "REVENUE"
	case Xfer:
		return "TRANSFER"
	case ConcSource:
		return "CONC_SOURCE"
	case Conc:
		return "CONC"
	case ConcXfer:
		return "CONC_TRANSFER"
	}
	return "?"
}

// Reason says why credits moved; finance-readable text lives in Describe.
type Reason int8

const (
	Purchase   Reason = iota + 1 // credits bought by the tenant
	Allocate                     // org budget divided to a project
	Borrow                       // project draws on the org pool
	Reserve                      // hold placed for a run
	Release                      // unused part of a hold returned
	Charge                       // metered minutes billed
	BookHold                     // hold placed for a booking
	BookCharge                   // booked slot time billed
	XferOut                      // credits leave a region's lease
	XferIn                       // credits arrive in a region's lease
	Forfeit                      // hold returned because run was refused/cancelled/failed
	ConcGrant                    // concurrency allowance created / moved
)

func (r Reason) String() string {
	switch r {
	case Purchase:
		return "purchase"
	case Allocate:
		return "allocate"
	case Borrow:
		return "borrow"
	case Reserve:
		return "reserve"
	case Release:
		return "release"
	case Charge:
		return "charge"
	case BookHold:
		return "book-hold"
	case BookCharge:
		return "book-charge"
	case XferOut:
		return "xfer-out"
	case XferIn:
		return "xfer-in"
	case Forfeit:
		return "return-hold"
	case ConcGrant:
		return "conc"
	}
	return "?"
}

// Describe gives the plain-English line a finance reader sees.
func (r Reason) Describe() string {
	switch r {
	case Purchase:
		return "Credits purchased"
	case Allocate:
		return "Organisation budget allocated to project"
	case Borrow:
		return "Project drew on organisation pool"
	case Reserve:
		return "Credits held for run (estimate)"
	case Release:
		return "Unused part of hold released"
	case Charge:
		return "Metered minutes charged"
	case BookHold:
		return "Credits held for slot booking"
	case BookCharge:
		return "Booked slot time charged"
	case XferOut:
		return "Credits moved out of this region's allowance"
	case XferIn:
		return "Credits moved into this region's allowance"
	case Forfeit:
		return "Hold returned, run not charged"
	}
	return ""
}

// Acct identifies one account. Node is a budget node (tenant org or project).
type Acct struct {
	Kind   AcctKind
	Node   int32
	Region int8 // meaningful for Lease and Hold only
}

// Leg is one side of a posting.
type Leg struct {
	A   Acct
	Amt int64
	Why Reason // optional per-leg reason; defaults to the posting's reason
}

// Entry is one row of the ledger.
type Entry struct {
	Txn     uint64
	T       int32
	Region  int8 // region whose ledger wrote it
	Acct    Acct
	Amount  int64
	Reason  Reason
	Ref     int64 // run id (>0) or booking id (<0)
	Attempt int16
	Tenant  int32
	Units   int32 // metered minutes for Charge entries
}

// RunState values written to run_events.
type RunState int8

const (
	RSubmitted RunState = iota + 1
	RQueued
	RRunning
	RDone
	RRefused
	RLost      // attempt lost (worker presumed dead) - will restart
	RPreempted // attempt pre-empted for a booking - will restart
	RForwarded // run handed to the other region
	RFailed    // gave up after max attempts
	RBookingActive
	RBookingDone
)

func (s RunState) String() string {
	return [...]string{"?", "SUBMITTED", "QUEUED", "RUNNING", "DONE", "REFUSED", "LOST", "PREEMPTED", "FORWARDED", "FAILED", "BOOKING_ACTIVE", "BOOKING_DONE"}[s]
}

// RunEvent is one row of run_events.
type RunEvent struct {
	Run     int64
	T       int32
	Region  int8
	State   RunState
	Attempt int16
	Tenant  int32
	Node    int32
	Note    int32 // refusal code / minutes, depends on State
	Typ     int8
	Est     int32
	Hold    int64
	Slot    int32
	Seq     int64
	Epoch   int32 // incarnation of the region that started the attempt (RRunning only)
	Free    bool  // RLost only: the loss used one of the tenant's free restarts
}
