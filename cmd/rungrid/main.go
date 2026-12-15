package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"runtime/pprof"
	"strings"
	"time"

	"rungrid/internal/grid"
	"rungrid/internal/report"
	"rungrid/internal/scenario"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: rungrid day|big|abuse|demo ...")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "day":
		cmdDay(os.Args[2:])
	case "demo":
		cmdDemo(os.Args[2:])
	case "abuse":
		cmdAbuse(os.Args[2:])
	default:
		fmt.Println("unknown command", os.Args[1])
		os.Exit(2)
	}
}

func cmdDay(args []string) {
	fs := flag.NewFlagSet("day", flag.ExitOnError)
	seed := fs.Uint64("seed", 42, "seed")
	scale := fs.Int("scale", 1, "multiply tenants, slots and runs")
	chaos := fs.Bool("chaos", true, "inject failures")
	prof := fs.String("cpuprofile", "", "write CPU profile")
	stm := fs.String("statement", "", "comma-separated tenant names to write end-of-day statements for")
	out := fs.String("out", "docs/samples", "directory for written output")
	explain := fs.Bool("explain", false, "write EXPLAIN ANALYZE plans of the heaviest queries")
	profSecs := fs.Int("profsecs", 0, "stop profiling (and exit) after this many seconds")
	fs.Parse(args)
	if *prof != "" {
		f, _ := os.Create(*prof)
		pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
		if *profSecs > 0 {
			go func() {
				time.Sleep(time.Duration(*profSecs) * time.Second)
				pprof.StopCPUProfile()
				os.Exit(0)
			}()
		}
	}
	ctx := context.Background()
	ws, err := scenario.Writers(ctx)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	spec := scenario.Spec{Seed: *seed, Scale: *scale, Chaos: *chaos}
	spec.Defaults()
	w := scenario.Build(ctx, spec, ws)
	res := scenario.Run(ctx, w, spec)
	summary(w, res)
	if *stm != "" {
		for _, name := range strings.Split(*stm, ",") {
			for _, t := range w.Dir.Tenants {
				if t.Name == name {
					if _, err := report.Statement(ctx, w, t, *seed, *out); err != nil {
						fmt.Println("statement:", err)
					} else {
						fmt.Println("wrote statement for", name, "to", *out)
					}
				}
			}
		}
	}
	if *explain {
		if err := report.Explain(ctx, w, *out, *scale); err != nil {
			fmt.Println("explain:", err)
		}
	}
	ws[0].Close()
	ws[1].Close()
}

func summary(w *grid.World, res scenario.Result) {
	fmt.Printf("wall %v  sim-end %d  runs %d\n", res.Wall, res.SimEnd, res.Runs)
	for _, r := range w.Regions {
		fmt.Printf("%s: %+v\n", r.Name, r.Stats)
	}
	fmt.Printf("outcomes: %v\n", w.Outcome)
	for _, e := range w.Events {
		fmt.Println("  EVENT", e)
	}
	for _, r := range w.Regions {
		fmt.Printf("%s ledger: posted=%d maxSpoolWhileDown=%d\n", r.Name, r.Ledger().Posted, r.Ledger().MaxSpool)
	}
	for _, l := range res.Check.Passed {
		fmt.Println("  PASS", l)
	}
	for _, l := range res.Check.Failures {
		fmt.Println("  FAIL", l)
	}
}

func cmdAbuse(args []string) {
	fs := flag.NewFlagSet("abuse", flag.ExitOnError)
	only := fs.String("case", "", "run one case: lowball | crash-farm | double-concurrency")
	out := fs.String("out", "docs/samples", "directory for the written results")
	fs.Parse(args)
	ctx := context.Background()
	os.MkdirAll(*out, 0o755)
	for _, a := range scenario.Cases() {
		if *only != "" && *only != a.Key {
			continue
		}
		before, err := scenario.RunCase(ctx, a, grid.BaselinePolicy(), "baseline")
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		after, err := scenario.RunCase(ctx, a, grid.DefaultPolicy(), "fixed")
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		probe := grid.BuildDirectory(1)
		txt := scenario.Table(a, a.Who(probe).Name, before, after)
		fmt.Println(txt)
		os.WriteFile(*out+"/abuse-"+a.Key+".txt", []byte(txt), 0o644)
	}
}
