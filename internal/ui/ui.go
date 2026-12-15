// Package ui serves the one-page view of a running simulation and accepts
// control commands (cut the link, kill things, change speed). All commands are
// executed on the simulation goroutine between clock steps and are written to
// the world's event log, so a live session stays explainable.
package ui

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"rungrid/internal/grid"
	"rungrid/internal/simclock"
)

//go:embed index.html
var indexHTML []byte

// Cmd is a control command from the page.
type Cmd struct {
	Op     string  `json:"op"`
	Region int     `json:"region"`
	N      int     `json:"n"`
	Value  float64 `json:"value"`
}

// Controller paces the simulation against wall time and serves snapshots.
type Controller struct {
	W        *grid.World
	Speed    float64 // simulated seconds per wall second
	Paused   bool
	Until    simclock.Time
	MaxRows  int
	OnFinish func(w *grid.World) // called once when the day has drained

	cmds      chan Cmd
	calls     chan func()
	snap      atomic.Pointer[[]byte]
	jump      simclock.Time
	mu        sync.Mutex
	status    string
	finished  bool
	auditJSON atomic.Pointer[[]byte]
}

// FastForward runs the simulation straight to t (before the page is watched).
func (c *Controller) FastForward(t simclock.Time) { c.W.Clock.RunUntil(t) }

func NewController(w *grid.World, speed float64, until simclock.Time) *Controller {
	return &Controller{W: w, Speed: speed, Until: until, MaxRows: 40, cmds: make(chan Cmd, 64), calls: make(chan func(), 64)}
}

// Run drives the simulation until ctx ends. It is the only goroutine that
// touches the world.
func (c *Controller) Run(ctx context.Context) {
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	last := time.Now()
	c.publish()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for drained := false; !drained; {
			select {
			case cmd := <-c.cmds:
				c.apply(cmd)
			case f := <-c.calls:
				f()
			default:
				drained = true
			}
		}
		now := c.W.Clock.Now()
		if !c.Paused {
			step := simclock.Time(c.Speed * 0.04)
			if c.jump > now {
				step = c.jump - now
				if step > 1800 {
					step = 1800
				}
			}
			if step < 1 {
				step = 1
			}
			target := now + step
			if now >= c.Until && c.W.Drained() {
				target = now
			}
			c.W.Clock.RunUntil(target)
			if c.jump != 0 && c.W.Clock.Now() >= c.jump {
				c.jump = 0
			}
		}
		if c.W.Clock.Now() >= c.Until && c.W.Drained() && !c.finished {
			c.finished = true
			if c.OnFinish != nil {
				c.OnFinish(c.W)
			}
		}
		if time.Since(last) > 120*time.Millisecond {
			c.publish()
			last = time.Now()
		}
	}
}

func (c *Controller) apply(cmd Cmd) {
	w := c.W
	switch cmd.Op {
	case "speed":
		c.Speed = cmd.Value
		c.jump = 0
	case "pause":
		c.Paused = !c.Paused
	case "jump":
		c.jump = simclock.Time(cmd.Value)
		c.Paused = false
	case "partition":
		w.Partition(cmd.N == 1)
	case "kill-workers":
		w.KillWorkers(int8(cmd.Region), max(cmd.N, 1))
	case "kill-region":
		w.KillRegion(int8(cmd.Region), 5*simclock.Minute)
	case "ledger":
		w.SetLedgerDown(int8(cmd.Region), cmd.N == 1)
	}
}

func (c *Controller) publish() {
	s := c.W.Snapshot(c.MaxRows)
	type view struct {
		*grid.Snapshot
		Speed  float64 `json:"speed"`
		Paused bool    `json:"paused"`
		Done   bool    `json:"done"`
		Status string  `json:"status"`
	}
	b, _ := json.Marshal(view{s, c.Speed, c.Paused, c.finished, c.status})
	c.snap.Store(&b)
}

// SetAudit stores the end-of-day audit for the page.
func (c *Controller) SetAudit(ck *grid.Check) {
	b, _ := json.Marshal(ck)
	c.auditJSON.Store(&b)
}

// Handler returns the HTTP handler.
func (c *Controller) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if p := c.snap.Load(); p != nil {
			w.Write(*p)
		}
	})
	mux.HandleFunc("/api/audit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if p := c.auditJSON.Load(); p != nil {
			w.Write(*p)
		} else {
			w.Write([]byte("null"))
		}
	})
	mux.HandleFunc("/api/runs", c.apiRun)
	mux.HandleFunc("/api/bookings", c.apiBooking)
	mux.HandleFunc("/api/cmd", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		var cmd Cmd
		if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		select {
		case c.cmds <- cmd:
			fmt.Fprint(w, "ok")
		default:
			http.Error(w, "busy", 503)
		}
	})
	return mux
}

// call runs f on the simulation goroutine and waits for it.
func (c *Controller) call(f func()) bool {
	done := make(chan struct{})
	select {
	case c.calls <- func() { f(); close(done) }:
	default:
		return false
	}
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

var typeByName = map[string]grid.ResType{"linux": grid.Linux, "windows": grid.Windows, "macos": grid.Mac, "mobile": grid.Mobile}

func (c *Controller) tenantByName(n string) *grid.Tenant {
	for _, t := range c.W.Dir.Tenants {
		if t.Name == n {
			return t
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// apiRun is the admit API for a run.
//
//	POST /api/runs {"tenant":"Team-001","project":1,"type":"linux","estimate_minutes":10,"duration_seconds":240}
//
// 202: accepted (credits held, queued or placed). 402: refused, not enough credits in the
// region that could take it. 409/503: other refusals. duration_seconds is the simulated
// worker's real run time (the grid never sees it); it defaults to the estimate.
func (c *Controller) apiRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST", http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Tenant   string `json:"tenant"`
		Project  int    `json:"project"`
		Type     string `json:"type"`
		Estimate int32  `json:"estimate_minutes"`
		Duration int32  `json:"duration_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	typ, ok := typeByName[in.Type]
	t := c.tenantByName(in.Tenant)
	if !ok || t == nil || in.Estimate < 1 || in.Project < 1 || in.Project > len(t.Projects) {
		writeJSON(w, 400, map[string]string{"error": "need tenant, project (1-based), type linux|windows|macos|mobile, estimate_minutes >= 1"})
		return
	}
	var ref grid.Refusal
	var reg *grid.Region
	var id int64
	if !c.call(func() {
		id = c.W.APIRunID()
		d := in.Duration
		if d <= 0 {
			d = in.Estimate * 60
		}
		ref, reg = c.W.Submit(grid.Arrival{ID: id, T: c.W.Clock.Now(), Tenant: t.ID, Proj: t.Projects[in.Project-1].Node, Type: typ, EstMin: in.Estimate, DurSec: d})
	}) {
		writeJSON(w, 503, map[string]string{"error": "simulation busy"})
		return
	}
	if ref == grid.Accepted {
		writeJSON(w, 202, map[string]any{"run": id, "decision": "accepted", "region": reg.Name, "tenant": t.Name})
		return
	}
	code := map[grid.Refusal]int{grid.RefCredits: 402, grid.RefDebt: 402, grid.RefBacklog: 429, grid.RefRegionDown: 503, grid.RefNoCapacity: 422}[ref]
	if code == 0 {
		code = 409
	}
	writeJSON(w, code, map[string]any{"decision": "refused", "reason": ref.String(), "tenant": t.Name})
}

// apiBooking is the admit API for a booking.
//
//	POST /api/bookings {"tenant":"Enterprise-001","project":1,"region":"East","type":"macos","slots":6,"start":"15:00","end":"16:00"}
//
// Times are simulated clock time-of-day and must be in the future. The whole cost is held at once.
func (c *Controller) apiBooking(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST", http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Tenant, Region, Type, Start, End string
		Project, Slots                   int
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	var h1, m1, h2, m2 int
	_, e1 := fmt.Sscanf(in.Start, "%d:%d", &h1, &m1)
	_, e2 := fmt.Sscanf(in.End, "%d:%d", &h2, &m2)
	typ, ok := typeByName[in.Type]
	t := c.tenantByName(in.Tenant)
	reg := map[string]int8{"East": grid.East, "West": grid.West}
	rid, rok := reg[in.Region]
	if e1 != nil || e2 != nil || !ok || !rok || t == nil || in.Project < 1 || in.Project > len(t.Projects) || in.Slots < 1 {
		writeJSON(w, 400, map[string]string{"error": "need tenant, project (1-based), region East|West, type, slots, start/end as HH:MM"})
		return
	}
	var b *grid.Booking
	var ref grid.Refusal
	if !c.call(func() {
		b, ref = c.W.Regions[rid].CreateBooking(t, t.Projects[in.Project-1], typ, in.Slots, simclock.HM(h1, m1), simclock.HM(h2, m2))
	}) {
		writeJSON(w, 503, map[string]string{"error": "simulation busy"})
		return
	}
	if ref != grid.Accepted {
		code := map[grid.Refusal]int{grid.RefCredits: 402, grid.RefRegionDown: 503}[ref]
		if code == 0 {
			code = 409
		}
		writeJSON(w, code, map[string]any{"decision": "refused", "reason": ref.String()})
		return
	}
	writeJSON(w, 201, map[string]any{"booking": -b.ID, "decision": "accepted", "region": in.Region, "held_credits": b.Cost})
}
