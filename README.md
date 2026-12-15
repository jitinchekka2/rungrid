# Run Grid

A run grid that schedules test runs onto limited capacity in two regions (East and West) and bills them by the minute in credits. Go + Postgres. The design document is [`docs/design.md`](docs/design.md).

## Run it

Prerequisites: Go 1.27.1+, Docker (for two Postgres 16 containers), `make`. Tested on an Apple M1 Pro, 10 cores, 16 GB, macOS, Docker Desktop (8 GB).

```bash
make demo          # starts both regions' databases, the UI and a simulated day with failures
# open http://localhost:8080
```

`make demo` fast-forwards to 08:30 simulated time and then plays the day at 300x. In the UI you can change speed, jump to 10:20, and inject failures yourself: cut the link between regions, kill workers, kill a service copy, take a ledger down. The scripted day cuts the link at **10:30 for 10 minutes**, kills workers at 11:05, kills East at 13:00, takes West's ledger down at 14:00 and kills West at 14:05. When the day drains, the page shows the invariant audit, and a tenant statement is written to `docs/samples/`.

| Command | What it does |
|---|---|
| `make demo` | One command: both regions, UI, simulated day (`SEED=42` by default) |
| `make day` | The day at scale 1 with failures; prints the audit and writes three tenant statements |
| `make abuse` | The three abuse cases, each before and after its fix, on the same seed |
| `make big` | The large day: ×100 (6,800 slots, 5,600 tenants, ~900,000 runs), prints wall time, writes query plans |
| `make test` | Unit tests (table-driven, no database needed) |
| `make samples` | Regenerates everything under `docs/samples/` |
| `make down` | Stops and deletes the databases |

Everything is a function of the seed: `go run ./cmd/rungrid day --seed 42` prints identical output every time.

## The admit API (served while `make demo` runs)

```bash
# a run: tenant, project, resource type, estimated minutes
curl -XPOST localhost:8080/api/runs -d '{"tenant":"Team-001","project":1,"type":"linux","estimate_minutes":10}'
#   202 {"decision":"accepted","region":"East","run":100000001}
#   402 {"decision":"refused","reason":"insufficient credits in region"}   (also 429 backlog, 503 region down)

# a booking: N slots of one type, in one region, for a future window (whole cost is held now)
curl -XPOST localhost:8080/api/bookings -d '{"tenant":"Enterprise-001","project":1,"region":"East","type":"macos","slots":3,"start":"15:00","end":"16:00"}'
#   201 {"booking":2,"decision":"accepted","held_credits":720}      409 if the slots are not available
```

`type` is `linux|windows|macos|mobile`. Times are simulated clock time. Optional `duration_seconds` on a run sets how long the simulated worker really takes (the grid never sees it; it defaults to the estimate).

## What is in the repo

```
cmd/rungrid          day | demo | abuse commands
internal/simclock    the only clock: event heap + seeded random streams
internal/ledger      double-entry ledger, outbox/spool, Postgres group-commit writer
internal/grid        region (admit, reserve, place, run, settle), scheduler + bookings,
                     simulated workers and their faults, credit/concurrency leases, link,
                     crash recovery, the end-of-day audit
internal/loadgen     the day from the assignment's tables
internal/scenario    the scripted day, failure schedule, the three abuse cases
internal/report      tenant statement (finance view + full double-entry), EXPLAIN plans
internal/ui          the one-page UI
docs/design.md       the design document (sections 6-19 of the brief)
docs/samples/        statements, ledgers, abuse before/after, large-day output and plans
```

## Sample output (all produced by the commands above)

| Deliverable | File |
|---|---|
| End-of-day statement for a tenant, seed 42 | `docs/samples/statement-Team-001.md` (also Enterprise-001, Free-001) |
| The ledger behind it (finance view and full double-entry) | `docs/samples/ledger-Team-001.csv`, `ledger-Team-001-full.csv`, `runs-Team-001.csv` |
| Abuse case 1, 2, 3 with seeds 1001, 1002, 1003 | `docs/samples/abuse-*.txt` |
| The large day: time, invariants, plans | `docs/samples/day-scale100-seed42.txt`, `explain-scale100.txt` |

## Honest limits

Read section 18 of the design document before judging the code. Short version: both regions run in one process on one simulated clock (for exact replay), the "ledger boundary" is a Go interface plus an outbox, not a network hop, and the local spool used while the database is down is modelled in memory.
