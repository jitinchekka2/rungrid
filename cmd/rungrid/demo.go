package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"

	"rungrid/internal/grid"
	"rungrid/internal/report"
	"rungrid/internal/scenario"
	"rungrid/internal/simclock"
	"rungrid/internal/ui"
)

// cmdDemo runs a simulated day behind the one-page UI. Both regions, both
// databases and the failure schedule are the same ones `day` uses.
func cmdDemo(args []string) {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	seed := fs.Uint64("seed", 42, "seed")
	scale := fs.Int("scale", 1, "multiply tenants, slots and runs")
	chaos := fs.Bool("chaos", true, "inject the day's failures (10:30 partition, kills, ledger outage)")
	speed := fs.Float64("speed", 300, "simulated seconds per wall second")
	addr := fs.String("addr", "localhost:8080", "listen address")
	out := fs.String("out", "docs/samples", "where the end-of-day statement is written")
	startAt := fs.Int("start", 8*3600+30*60, "simulated second to fast-forward to before slowing down")
	fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ws, err := scenario.Writers(ctx)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer ws[0].Close()
	defer ws[1].Close()
	spec := scenario.Spec{Seed: *seed, Scale: *scale, Chaos: *chaos}
	spec.Defaults()
	w := scenario.Build(ctx, spec, ws)
	c := ui.NewController(w, *speed, spec.Until)
	if *startAt > 0 {
		c.FastForward(simclock.Time(*startAt))
	}
	c.OnFinish = func(w *grid.World) {
		for _, r := range w.Regions {
			r.Ledger().SetDown(false)
			r.Ledger().Flush()
		}
		ck := w.Audit(ctx)
		c.SetAudit(ck)
		for _, l := range ck.Failures {
			fmt.Println("FAIL", l)
		}
		t := w.Dir.Tenants[0]
		if _, err := report.Statement(ctx, w, t, *seed, *out); err != nil {
			fmt.Println("statement:", err)
		} else {
			fmt.Printf("end of day: audit ok=%v; statement for %s written to %s\n", ck.OK, t.Name, *out)
		}
	}
	srv := &http.Server{Addr: *addr, Handler: c.Handler()}
	go func() {
		fmt.Printf("Run Grid UI: http://%s   (seed %d, scale %d, chaos %v)\n", *addr, *seed, *scale, *chaos)
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			fmt.Println(err)
			stop()
		}
	}()
	c.Run(ctx)
	srv.Shutdown(context.Background())
}
