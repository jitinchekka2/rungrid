// Package simclock is the only source of time in the system. Nothing in the
// grid, the ledger or the workers may call time.Now(); everything asks the
// Clock. Events fire in (time, insertion-order) order, so a run is a pure
// function of its seed.
package simclock

import (
	"container/heap"
	"hash/fnv"
	"math/rand/v2"
)

// Time is simulated seconds since 00:00 of the simulated day.
type Time int64

const (
	Second Time = 1
	Minute Time = 60
	Hour   Time = 3600
	Day    Time = 24 * Hour
)

// HM builds a Time from hours and minutes.
func HM(h, m int) Time { return Time(h)*Hour + Time(m)*Minute }

type event struct {
	at  Time
	seq uint64
	fn  func()
}

type eventHeap []event

func (h eventHeap) Len() int { return len(h) }
func (h eventHeap) Less(i, j int) bool {
	if h[i].at != h[j].at {
		return h[i].at < h[j].at
	}
	return h[i].seq < h[j].seq
}
func (h eventHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *eventHeap) Push(x any)   { *h = append(*h, x.(event)) }
func (h *eventHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = event{}
	*h = old[:n-1]
	return e
}

// Clock is a discrete-event clock. It is single-threaded by design.
type Clock struct {
	now  Time
	seq  uint64
	q    eventHeap
	Seed uint64
}

func New(seed uint64) *Clock { return &Clock{Seed: seed} }

func (c *Clock) Now() Time { return c.now }

// At schedules fn at absolute time t (never in the past).
func (c *Clock) At(t Time, fn func()) {
	if t < c.now {
		t = c.now
	}
	c.seq++
	heap.Push(&c.q, event{at: t, seq: c.seq, fn: fn})
}

// After schedules fn d seconds from now.
func (c *Clock) After(d Time, fn func()) { c.At(c.now+d, fn) }

// Pending reports queued events.
func (c *Clock) Pending() int { return len(c.q) }

// NextAt returns the time of the next event, or false when idle.
func (c *Clock) NextAt() (Time, bool) {
	if len(c.q) == 0 {
		return 0, false
	}
	return c.q[0].at, true
}

// Step runs exactly one event; false when none left.
func (c *Clock) Step() bool {
	if len(c.q) == 0 {
		return false
	}
	e := heap.Pop(&c.q).(event)
	c.now = e.at
	e.fn()
	return true
}

// RunUntil executes every event with at <= until and leaves now == until.
func (c *Clock) RunUntil(until Time) {
	for len(c.q) > 0 && c.q[0].at <= until {
		c.Step()
	}
	if c.now < until {
		c.now = until
	}
}

// Stream returns a deterministic random stream named by purpose. Adding a new
// consumer never shifts the numbers another consumer sees.
func (c *Clock) Stream(name string) *rand.Rand { return NewStream(c.Seed, name) }

// NewStream derives an independent PCG stream from (seed, name).
func NewStream(seed uint64, name string) *rand.Rand {
	h := fnv.New64a()
	h.Write([]byte(name))
	return rand.New(rand.NewPCG(seed, h.Sum64()))
}
