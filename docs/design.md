# Run Grid: design document

Go, Postgres, a simulated clock. Two regions (East, West) place test runs on 44 + 24 slots and bill them by the minute in credits. This document is organised as sections 6 to 19 of the brief. Every number in it was measured by a command in the README unless it says otherwise; sample output is in `docs/samples/`.

**The shape of the answer in one paragraph.** A tenant's credits live in a double-entry, append-only ledger. Each region holds a **lease**: the part of every budget it is allowed to spend on its own, as a ledger account. A run is admitted by moving credits from lease to a **hold**, placed on a slot, metered by the region's own clock, and settled by moving the hold to **revenue** and the rest back to the lease. A region never spends more than its lease, so two regions that cannot see each other cannot overspend a budget. That one rule is what makes R1 and R10 hold together, and the price is paid in availability (a region may refuse a run its tenant could afford globally). Where rules collide I made one give way, put a number on how far, and wrote the decision into code (§10).

---

## 6. Boundaries

**One service per region, with the ledger as a module inside it.** Each region is a copy of the same service: admission, scheduler, simulated workers, and a ledger module backed by that region's own Postgres. The two regions share nothing but a link that moves credits and concurrency allowance between them.

```mermaid
flowchart LR
  subgraph East
    A1[admit] --> S1[scheduler + slots]
    A1 --> L1[(ledger cache + outbox)]
    S1 --> L1
    W1[workers] --> S1
    L1 -. group commit .-> P1[(Postgres East)]
  end
  subgraph West
    A2[admit] --> S2[scheduler + slots]
    A2 --> L2[(ledger cache + outbox)]
    S2 --> L2
    W2[workers] --> S2
    L2 -. group commit .-> P2[(Postgres West)]
  end
  L1 <-- "lease / concurrency transfers (link)" --> L2
```

**Why not separate scheduler and ledger services.** The brief's subject is the join between them. Every placement needs a credit decision and every settlement needs a slot release; a network hop on each would make R6 (placement continues when the ledger is slow or down) a distributed-systems problem before it is a billing problem. I kept the seam as a Go package boundary with a narrow interface, so that it can be cut later (§19).

**What crosses the seam.** Only *balanced postings*: a list of legs `(account, amount)` that sum to zero, plus a reason and a reference (run or booking). The scheduler never changes a balance directly. Reads go the other way: the scheduler reads the ledger's **cached balance** of one account (the lease) to decide admission.

| | Scheduler side when the ledger is down | Ledger side when the scheduler is down |
|---|---|---|
| Behaviour | Keeps admitting and placing from cached lease balances (R6). Postings go to a local spool and drain when the database is back. Measured: West ledger down 14:00 to 14:15 at scale 100 spooled up to 8,541 entries and drained with no loss. | Nothing is lost that was durable. On restart the region rebuilds balances from `entries` and live runs from `run_events` (Q1 and Q3 in §8). |
| Limit | Credits cannot be created by the outage: the cache only ever spends a lease. A crash loses only the unflushed window, as in §9. | Up to one group-commit window (15 simulated seconds) of postings is lost with the process; they are lost *together* (all-or-nothing per batch), so no hold is orphaned. |

---

## 7. The life of a run, a hold and a booking

### Run

```mermaid
stateDiagram-v2
  [*] --> Queued: Submit accepted (hold placed)
  [*] --> Refused: Submit refused (no hold)
  Queued --> Running: placed on a slot (region)
  Queued --> Refused: waited 10 min, or no credits to start (region, hold returned)
  Running --> Done: completion report accepted (region settles)
  Running --> Queued: attempt lost or pre-empted (region), restarts at front
  Running --> Failed: 3 attempts lost (region, hold returned)
  Done --> [*]
  Refused --> [*]
  Failed --> [*]
```

Only the **region that owns the run** moves it. A worker can only *report*; the report is accepted if it carries the current fence and the run is still Running. The fence is the attempt number *and* the region's incarnation: a counter the region makes durable each time it restarts, because an attempt number started inside the group-commit window is lost by a crash and would otherwise be handed out again. The load generator, the UI and the API can only submit.

### Hold

```mermaid
stateDiagram-v2
  [*] --> Held: Reserve (lease to hold) at admission
  Held --> Held: top-up to 3x estimate before placement (lease to hold)
  Held --> Settled: Charge minutes (hold to revenue), release the remainder (hold to lease)
  Held --> Returned: refused / failed (hold to lease)
  Held --> PartlyCharged: lost attempt beyond free quota (hold to revenue for those minutes)
  PartlyCharged --> Held
```

A hold exists in exactly one region's ledger. It is created and closed only by the region that admitted the run, in the same posting as the state change it explains.

### Booking

```mermaid
stateDiagram-v2
  [*] --> Upcoming: CreateBooking (whole window cost held)
  Upcoming --> Active: window start: free slots, then own runs adopted, then pre-empt others
  Active --> Done: window end: slots released, whole cost charged
```

A booking belongs to one region. Only that region activates and finishes it (timers on the simulated clock). The booker is charged for the **whole window**, used or idle.

---

## 8. Data model

Two tables per region, plus in-memory state rebuilt from them.

```sql
entries    (txn bigint, t int, region smallint, kind smallint, node int, acct_region smallint,
            amount bigint, reason smallint, ref bigint, attempt smallint, tenant int, units int)
run_events (run bigint, t int, region smallint, state smallint, attempt smallint, tenant int,
            node int, note int, typ smallint, est int, hold bigint, slot int, seq bigint,
            epoch int, free boolean)         -- incarnation that started the attempt; a lost attempt that used a free restart
incarnations (region smallint, n int)        -- one row per restart, written before the region comes back
-- R5 enforced by the database, whatever the application does:
CREATE UNIQUE INDEX entries_charge_once ON entries (ref, attempt)
  WHERE reason = <charge> AND kind = <revenue>;
-- read side (built after the load): entries(kind,node,acct_region) INCLUDE (amount),
--   entries(ref), entries(tenant,t), run_events(run,seq)
```

**The ledger.** An *account* is `(kind, node, region)`. Kinds: `SOURCE` (minus everything ever purchased), `LEASE` (what a region may spend on a budget node), `HOLD`, `REVENUE`, `TRANSFER` (credits in flight between regions), and three mirrors for the concurrency allowance. A budget node is a project or the tenant's organisation pool (credits are divided among projects at purchase; 20% stays in the pool for multi-project tenants and is borrowed on shortage). Every posting sums to zero (`Post` panics otherwise, and the audit re-checks it in SQL).

**A balance is `SUM(amount)` over its entries.** The cache in memory is the same sum, kept incrementally. After every simulated day the audit re-derives all balances from Postgres and requires the cache to equal them: 47,194 East accounts and 47,521 West accounts matched at scale 100.

**Money movements.** `Reserve` lease to hold; `Charge` hold to revenue plus the remainder back to the lease (one posting, three legs); `XferOut`/`XferIn` lease to transfer to lease across regions.

**The three heaviest queries**, `EXPLAIN (ANALYZE, BUFFERS)` on the East database after the ×100 day (4,156,293 entries, 1,789,206 run events; full plans in `docs/samples/explain-scale100.txt`; times vary by up to 2× between runs on Docker Desktop with the same plan; Q1 has measured 343 to 736 ms):

| Query | Used for | Plan | Time |
|---|---|---|---|
| Q1 `SELECT kind,node,acct_region,sum(amount) FROM entries GROUP BY 1,2,3` | the audit; first step of recovery | Parallel Seq Scan, partial then finalize HashAggregate, 3 workers | **736 ms** |
| Q2 one tenant's ledger lines `WHERE tenant=$1 ORDER BY t,txn,kind,node` | the finance statement | Bitmap Index Scan on `entries_tenant_t`, then sort; about 32,000 rows | **20 ms** |
| Q3 latest event of every run (`DISTINCT ON (run) ... ORDER BY run, seq DESC`, then filter to live states) | crash recovery | Index Scan on `run_events_run` + Incremental Sort; reads all 1.79 M events to return 0 live runs | **1,083 ms** |

Q3 is the weak one: it reads every event and filters after. At the end of a day that is acceptable; mid-day on a restart the table is smaller. It is the first thing that breaks at 10× (§16).

**What happens when 400 runs draw on one budget in the same minute.** There is no balance row to lock. The balance is one entry in a single-threaded in-memory map, so 400 `Submit`s serialise in memory: each reads the project lease, posts one balanced `Reserve` (2 entries) and moves on. If the project lease is short, the same call borrows from the organisation pool (one more posting) and, if the link is up, pulls from the other region. The 800 entries reach Postgres in one `COPY` per 15-second window. Two consequences are real and chosen: (1) throughput on one budget is CPU-bound, not lock-bound; (2) the window means a crash loses up to 15 seconds of admissions (§9). Concurrency is enforced separately: of the 400, at most 30 (the enterprise limit) are released to the scheduler at once; the rest wait in the tenant's backlog, holding their credits.

---

## 9. Failure table

*Each cell: what happens to the run / what happens to the credits.* "Spool" is the local durable queue used while the database is unreachable. (In this build the spool is modelled in memory and survives a simulated process crash; a real one is a file. See §18.)

| Thing that dies | Admit | Reserve | Place | Run | Settle |
|---|---|---|---|---|---|
| **A worker** | n/a / n/a | n/a / n/a | n/a / n/a | Heartbeats stop; after 180 s the attempt is **presumed lost**, the run restarts at the front of its queue (max 3 attempts, then Failed) / hold stays; lost minutes are free up to the tenant's quota, billed beyond it (§14) | Dies after reporting: nothing. Dies before: same as Run / the settlement is made once, by the surviving attempt |
| **A service copy** (process killed, memory gone) | An admission still in the unflushed window is **lost** (the tenant must resubmit; a repeated id is deduplicated only while the run is live, and the HTTP API assigns ids itself) / lost with its hold in the same batch, so no credits stranded | As Admit / as Admit | Queue and slots rebuilt from `run_events`; runs not yet recorded as running re-enter the queue, and the region stops the workers it has no record of (the new incarnation fences any report they still send) / holds rebuilt from `entries` | Workers keep running. Recovered Running runs get a fresh liveness clock / holds intact; a lost attempt is billed only up to the last heartbeat the region saw, which after a restart is the attempt's start, so downtime is never billed | A settlement is **acknowledged only once its batch is handed to the database writer** (or the spool), so the worker re-reports until acked (every 60 s); the report is accepted once / the charge is posted once (unique index on `(ref, attempt)`) |
| **A database connection** | Region keeps admitting from cache / spool | Same / same | Same / same | Same / same | Settles in memory; entries spool. A connection failing *mid-batch* rolls the batch back (one transaction). **Gap:** the writer records the error and stops; there is no automatic retry (§18) |
| **The ledger (database down)** | Admit continues against cached leases (R6) / postings spool, balances in memory stay correct | Same / same | Same / same | Same / same | Same / same. Restart of the service *while* the database is down waits (it cannot rebuild) and retries every minute |
| **The link between regions** | Each region admits from its own lease / no transfers; a region refuses (credits) a run its tenant could afford globally | Same / lease is a hard cap, so **overdraft 0** | Each region places on its own slots; no spill-over to the other region | Unaffected | Unaffected. Concurrency allowance frozen at each region's share |

Three consequences worth stating plainly: a tenant can be told "accepted" for a run that a crash then forgets (≤15 s window, no money effect); a crash between the two halves of a cross-region transfer can **strand** credits in the in-flight account (never duplicate them; §11); and a restart needs the database. "Acknowledged" means handed to the writer, not committed: in this build a crash never kills the writer, so the two are the same, but a real deployment must acknowledge after the commit (§18).

---

## 10. The rules that collide

The brief says the rules cannot all hold and the grid is too small for the peak. Each row is enforced in code (file noted), not in a comment.

| # | Collision | Decision | The number | What I gave up |
|---|---|---|---|---|
| 1 | **R1 vs R2**: a run may cost more than its hold | R2 holds up to the 3× tolerance the brief promises; beyond it R2 gives way. Before placement a run's hold is raised to **3× its estimate** (`topUpForStart`); a run is **stopped at 3× its own estimate** (`Farm.Start`), and no settlement bills past that point (`OnComplete`). | Overdraft: **0**. Verified: 900,000 runs, max overspend 0. | Honest tenants pay for headroom they do not use (credits tied up), and a Free tenant with 500 credits cannot start a mobile run estimated above 16 minutes (3 × 16 × 10 ≤ 500). A test that truly runs >3× its estimate is stopped. |
| 2 | **R3 vs R4**: priority vs the 10-minute wait | Four classes (urgent, high, normal, low), FIFO within one. A run waiting **8 minutes** is promoted to urgent (R3 gives way). A run still waiting at **10 minutes** is **refused, uncharged** (R4 is kept by refusing, never by silently breaching). No pre-emption for priority. | Longest wait for capacity before start: **599 s** (promise 600), both days. The clock starts when a run is queued, so a run recovered after a crash, or restarted after a lost attempt, starts a new wait. | At the peak some Free and Team runs are refused rather than delayed. An enterprise run behind a block of long Free runs is refused too (no priority pre-emption). |
| 3 | **R4's clock** | R4 counts from when a run is *eligible*, i.e. it has concurrency headroom. Time behind a tenant's own concurrency limit is the tenant's own queue. | Longest such wait measured: **41,635 s (11.6 h)** in the worst region for the enterprise tenant: its day's work (about 21 hours at 30 concurrent) barely fits under its own limit. | A strict reading of R4 (submission to start) is **not met** for the enterprise tenant. This is a choice, stated here, not hidden. |
| 4 | **R1 vs R10** (partition) | **Hard lease cap per region** (chosen over a bounded overdraft, which would keep more runs flowing but let R1 bend). | Overdraft from a partition: **0**. | A region can refuse a run whose tenant has plenty of credits in the other region. |
| 5 | **R6 vs R1** (ledger down) | Placement continues from the cache; entries spool. | Bounded by the lease, same as row 4. | Postings wait in the local spool; in this build it is modelled in memory (§18). |
| 6 | **R7 vs R5/R8** (free restarts) | Platform-caused loss is free **up to a quota**: 3 per tenant per day plus 3% of admissions, split across regions (East 2 / West 1 of the floor). | Free minutes an abuser can take: bounded by the quota (§14). | A tenant with real infrastructure flakiness beyond the quota pays for lost attempts. |
| 7 | **R9 vs R2/R7** (overrun into a booking) | Booked slots are free at window start. Own runs keep their slots (adopted into the booking). Others' runs are **pre-empted** (capacity, not billing, so R2 stands) and restarted free (R7); the platform eats the minutes. | 5 pre-emptions in 100 bookings at scale 100; **0** unbooked slots at window start (R9 audit). | If a booking holds *every* slot of a type for longer than 10 minutes, pre-empted runs cannot restart in time and are **refused uncharged** (a unit test pins this). |
| 8 | **R9 vs utilisation** | Placing a run near a booking is allowed only if it is expected to finish first (§12). | Idle time before a booking: up to 1.5 × the run's estimate per slot. | Some free slots sit idle before a booking even though a run could have used them. |
| 9 | **R3 fairness vs R10** (concurrency) | A tenant's concurrency limit is a pool split between regions as a lease. | Concurrency-limit breaches: **0** (baseline: up to 17 over the limit). | A tenant cannot burst past its local share during a partition. |

---

## 11. Two regions

**How one budget is spent from two places.** It is *divided*, not shared. At purchase each tenant's credits are split into the two regions' lease accounts, capacity-proportionally: East 65% (44 of 68 slots), West 35%. **I decided that number**; it is `Config.EastShare`. A region can spend only what is in its own lease, so while the regions are apart the sum of what they can spend is at most what the tenant has, with no coordination. The same is done for the concurrency allowance and the free-restart quota.

**How many credits may a region spend on its own?** Exactly its lease balance at that moment. Not a fraction of it, not an overdraft.

**Moving credits (link up).** When a region's lease is short for a request it first checks that the credits exist where it can reach them (its own project lease, its org pool, and, if the link is up, the other region's). Only then does it pull: the shortfall, or half the other region's free lease if larger, so the next request is local. Pulls happen on demand inside `Submit` and at placement; the concurrency allowance rebalances once a minute. Both are *pulls by the region that needs credits*.

**Cross-region transfer safety.** A transfer is two postings, one in each region's ledger, through the in-flight `TRANSFER` account. The sender's posting is handed to its database writer **first**; only then does the receiver post its half. A crash between the two can leave credits in `TRANSFER` (visible, flagged by the audit, reclaimable by an operator), but it cannot put the same credits in both leases. `TestTransferSenderDurableFirst` pins the ordering.

**What happens on reconnect.** Nothing special: there is no reconciliation step because leases are separate accounts. Pulls and concurrency rebalancing simply resume. Surplus stranded in the wrong region flows back on demand.

**Apart for two hours instead of ten minutes.** Safety is identical (overdraft stays 0, concurrency stays within limit). Availability degrades in proportion to how skewed a tenant's demand is against its split. A Free tenant (500 credits) has 325 in East and 175 in West: if all its traffic lands in West it can spend 175 of its 500 credits for the whole outage and is refused beyond that; Team and Enterprise tenants hold lease far above a day's spend in either region (West: 175,000 for the enterprise tenant against about 73,000 spent in the sample day), so only the small tenants feel it. Concurrency is frozen at the split (a Free tenant gets 1 + 1). This is from the mechanism, not a measurement (§18).

---

## 12. Bookings and wrong estimates

**What may be placed on a slot shortly before a booking starts?** A run may start on an unbooked slot only if it is *expected to finish before the booking starts or the slots still suffice*. `canPlaceUnbooked` takes the run's start plus **1.5 × its estimate** (`Policy.Guard`) as its horizon; if a booking begins inside the horizon and the number of busy slots (this run plus unbooked runs expected to still be running at the booking's start) would exceed the slots left after the booking, the run waits even though a slot is free. This is why a day at scale 100 needed only 5 pre-emptions across 100 bookings.

**What happens when a run overruns into one?** At window start the region (1) gives the booker free slots, (2) lets the booker's **own** running runs keep their slots (they are adopted into the booking, and the minutes inside the window are covered by the booking so they are not billed twice), and (3) **pre-empts** other tenants' runs, newest first (least work lost), restarting them free. R2 is not broken: the stop is for capacity, not billing. If the booking occupies the whole type for more than 10 minutes the pre-empted runs are refused uncharged (§10 row 7).

**What do idle, held slots cost, and who pays?** The booker pays **rate × slots × window**, charged when the window ends from a hold taken when the booking was made: 6 macOS slots × 60 minutes × 4 = **1,440 credits** for the enterprise booking. In the sample day (seed 42) the enterprise tenant ran about 113 slot-minutes of its own work inside the 360 slot-minutes it booked, so roughly two thirds of what it paid was idle. The platform pays too, in opportunity: East's six macOS slots cannot serve anyone else for that hour (West's two remain). I did not build a booking refund or release; it is a product decision and a cut (§18).

**Wrong estimates.** Estimates matter in three places: the admission hold (1× estimate), the top-up before placement (3×), and the booking guard (1.5×). An estimate that is 3× too low costs the tenant a stop at 3× (§14, case 1); one that is 3× too high costs it credits held (not charged) while the run waits and runs.

---

## 13. Who owns the clock

**The region measures the minutes.** Time is the region's simulated clock (in production, the region host's monotonic clock). A worker *reports* a completion with the end time it claims; the region **caps that claim at now and at the attempt's stop limit** (a worker cannot bill more than elapsed time, or more than the hold covers) and **floors it at the last heartbeat the region itself observed** (a worker cannot under-report below proof of life). Time inside a booking window is subtracted (it is already paid). The charge is `ceil(seconds / 60)` minutes (minimum 1 for a run) × the rate of the resource type.

| Event | What happens |
|---|---|
| **Worker stalls** (silent) | Under 180 s: the run continues; when the report arrives it is accepted and the stall is **billed** (the tenant held the slot). Over 180 s: presumed lost, attempt abandoned, run restarts. |
| **Worker reports twice** | The first report settles the run and removes it from the live set; the second finds nothing and is counted as a duplicate (15,623 + 8,500 at scale 100). Independently, the database's unique index on `(ref, attempt)` refuses a second charge. |
| **Worker returns after being presumed dead** | Its report carries the old fence. If the run has restarted, the report is **stale** and dropped (4,325 + 2,484 at scale 100). |
| **A restart is billed twice?** | No: a lost attempt is billed only beyond the free quota, and each attempt number can be charged at most once. |

**Where credits could leak** (each is checked or bounded):
- *Rounding.* Per run the tenant overpays up to 59 seconds; the platform never underbills. A run with billed lost attempts is rounded once per billed attempt (at most 3).
- *Retries.* Duplicate and stale reports (above). An *unacknowledged* settlement is reported again until acknowledged.
- *Restarts.* Free restarts are the abuse path in §14, case 2. A billed lost attempt is charged only up to the last heartbeat the region observed; after a region restart that is the attempt's start, so downtime is never billed.
- *Booking overlap.* A booked run's in-window minutes are free because the booking was paid; a booking that delivers fewer slots than booked would be a leak. The R9 audit checks zero shortfall.
- *Under-reporting workers.* Bounded by the heartbeat floor to the heartbeat interval (one minute) plus a stall.
- *Over-claiming workers.* Capped at the stop limit, so no settlement exceeds its hold (§17).
- **Not covered:** clock skew between a region and its workers is not modelled, and a malicious worker that also forges heartbeats is out of scope (workers are platform-run).

---

## 14. Abuse

Each case was found by reasoning about the rules and then **shown in a seeded run on the baseline policy** (`BaselinePolicy`, all fixes off), then closed and rerun on the same seed. `make abuse` reproduces all three; tables are in `docs/samples/abuse-*.txt`.

**Case 1: lowball the estimate** (seed 1001; tenant Team-001; 300 mobile runs, each estimated at 1 minute, each really 20).
Rules strained: R2 + R1. The hold is for 1 minute; the run is never killed, so it is charged 20; the lease goes negative.

| | Before | After |
|---|---|---|
| Credits bought | 20,000 | 20,000 |
| Charged | 21,200 | 8,700 |
| **Spent beyond what it bought** | **1,200** | **0** |
| Runs finished / stopped at 3× | 106 / 0 | 290 / 290 |

*Fix:* hold raised to 3× before placement, run stopped at 3× its estimate. *Honest tenant it hurts:* one whose test genuinely runs more than 3× its estimate is stopped, and a Free tenant cannot start a long mobile run (§10 row 1).

**Case 2: crash your own host** (seed 1002; Free-002; each first attempt kills its worker at 95%).
Rules strained: R7 + R8. Every lost attempt is free, and so is nearly all the work it did.

| | Before | After |
|---|---|---|
| Minutes run and never billed | **87** | **8** |
| Minutes billed for runs | 102 | 122 |

*Fix:* a free-restart quota (3 per tenant per day plus 3% of admissions, split across regions); beyond it, lost attempts are billed for the minutes they ran. *Honest tenant it hurts:* one whose tests really are flaky beyond the quota (or who is unlucky in a bad platform hour) pays for platform losses.

**Case 3: use the concurrency limit twice** (seed 1003; Free-003; 100 runs at once).
Rules strained: R10 + the plan limit (and so fairness to other tenants: each region enforced the full limit locally). A tenant with limit 2 ran 4 at once, and across the whole day some tenant ran up to 17 over its limit.

| | Before | After |
|---|---|---|
| Most runs at once (limit 2) | **4** | **2** |
| Worst limit excess, any tenant | 17 | 0 |

*Fix:* the limit is a pool split between regions as a lease; a region places only within its share; spare share moves only while the link is up. *Honest tenant it hurts:* a tenant whose work is all in one region sees only that region's share during a partition (1 of its 2, for a Free tenant), and up to a minute of lag in rebalancing otherwise.

Side finding from the baseline audit: even without abusers, tenants whose estimates were 3× low overspent (Free-007 by 96). The baseline policy violated R1 on an *honest* day; case 1's fix closed that too.

---

## 15. Patterns

| Pattern | Where |
|---|---|
| **Append-only double-entry ledger** (event sourcing for money) | `internal/ledger`: entries only ever appended; balances derived |
| **Lease / escrow** | per-region credit and concurrency allowances; how one budget is spent from two places |
| **Outbox + group commit** | `Ledger` buffers postings; `Writer` commits them in batches via `COPY` every 15 simulated seconds |
| **Idempotency key + fencing token** | `(ref, attempt)` unique index; `(incarnation, attempt)` on every worker report, the incarnation made durable at each restart |
| **Ack after hand-off** | a worker's completion is acknowledged only once its settlement is handed to the writer; unacked reports are repeated |
| **State machine owned by one actor** | a run/hold/booking is mutated only by its region |
| **Discrete-event simulation with a virtual clock** | `internal/simclock`: one event heap, seeded streams named by purpose |
| **Priority queue with aging** | `internal/grid/sched.go`: four class heaps per resource type, lazy invalidation |
| **Crash-only recovery** | a region restarts only by rebuilding from the database |

**Considered and rejected: synchronous two-phase commit (or consensus) for the global balance.** Every reserve would require both regions, so a partition would stop both from admitting (R10 broken) and each admission would pay a cross-region round trip. Leases give up some utilisation (credits stranded in the wrong region) to keep every region autonomous. I also rejected pre-empting low-plan runs to place high-plan ones (R3 by force): each pre-emption is a free restart (R7) that the platform pays for, and it is the most obvious abuse amplifier.

---

## 16. Throughput

**Machine:** Apple M1 Pro, 10 cores, 16 GB, macOS 27.0.1, Go 1.27.1, Postgres 16 in Docker Desktop (8 GB VM, data on tmpfs, unlogged tables, `synchronous_commit=off`). **Measured final:** the ×100 day (6,800 slots, 5,600 tenants, **900,000 runs**, both regions, failures injected) finished in **39 to 40 seconds** of simulation wall time over three runs (**43 to 45 s** for the whole process; limit: 20 minutes), peak process memory 337 to 366 MB, all 13 checks held, identical output each time. It writes 4,156,520 East and 2,271,364 West ledger entries: about 7 per run. `docs/samples/bigday-measurement.txt`.

**The path there, in order of what I measured:**

1. *First ×100 run:* 1 min 33 s, but **two invariants failed** (§17). Correctness came first.
2. *At scale 20, before any tuning:* 66 s, of which the simulation itself used **0.6 s of CPU**. The program was waiting for Postgres: it committed one small batch per simulated second (172,800 commits a day). **Fix:** a 15-simulated-second group-commit window; scale 20 dropped to 18 s.
3. *After the correctness fixes the ×100 day did not finish in 12 minutes.* A CPU profile of the first 75 seconds put **30 of 71 seconds in `Ledger.Post` called from `transfer`**. Runs that could not afford their 3× top-up retried every second, each retry **pulling credits across regions** and back. **Fix:** (a) check that the credits exist where reachable *before moving anything*; (b) back a failed run off for 30 simulated seconds. Result: about 38 s.
4. *After the crash-recovery fixes in §17:* 39 to 40 s, within the run-to-run noise of this machine (up to 3 s).

**The bottleneck now** is the single simulation thread and the COPY stream to Postgres, about equal.

**What breaks at 10× (9 M runs, 64 M entries a day):** (1) Q3 recovery grows linearly: 10 to 15 s at the end of a day, so a restart becomes an outage. It needs a `live_runs` table or a partial index on non-terminal states. (2) Q1 (balance derivation) grows to a few seconds, so the audit needs a snapshotted balance table. (3) Per-minute loops over all running runs and all tenants are O(n) on one thread: shard by tenant. (4) One Postgres per region on one disk: partition `entries` by day. (5) Memory 3.5 GB is fine; the account map (470 k accounts) is fine.

---

## 17. Proving it

**No credit created or lost, as invariants checked after every simulated day** (`World.Audit`, run by `make day`, `make big`, `make abuse` and the UI):

| | Invariant | How |
|---|---|---|
| I1 | Every posting sums to zero, in each region | SQL `GROUP BY txn HAVING sum(amount) <> 0` |
| I2 | No credit left in `TRANSFER`: every cross-region transfer completed in both ledgers. (The global and per-tenant sums are also checked, but they follow from I1, since every posting is balanced and belongs to one tenant.) | derived from Postgres |
| I3 | Every tenant's credits net to zero across its projects and both regions (a consequence of I1; kept as a cheap cross-check) | per tenant |
| I4 | Concurrency allowance conserved across regions | derived |
| I5 | Cached balance = sum of entries, for every account | cache vs Postgres |
| I6 | All holds settled or returned: every hold account is zero | derived, per account |
| R1 | No tenant charged more than it bought | revenue vs source |
| R4 | Longest wait for capacity ≤ promise (+2 min slack for timer granularity; measured 599 s; the wait restarts after a crash, §10 row 2) | region stats |
| R5 | Minutes billed in the ledger survive to the database: the ledger's in-memory count of charged minutes, less what a crash lost, equals SQL `sum(units)` | counter vs SQL |
| R9 | Every booked slot was free at its window start | per booking |
| — | Concurrency limit never exceeded, sampled every simulated minute | both regions |

**Bugs my seeded runs found.** The clearest: the **first ×100 run** with seed 42 passed 11 of 13 checks and failed two: *R1 overspend: Free-4579 spent 275 more than it bought* and *R5: metered 5,847,857 vs ledger 5,847,848 minutes*. Scale 1 passed both, because the causes need volume (rare overruns on small tenants; a service kill landing on settlements). Two mechanisms: (1) a run's charge could exceed its hold (the hold was 1× the estimate and the run was allowed to run 3× over), so a small tenant's lease went negative; (2) a worker's completion was acknowledged when the region settled it *in memory*; if the service was killed before that settlement reached the database, the minutes had been metered but the ledger never saw them. **Fixes:** top up the hold to 3× before placement and stop at 3×; acknowledge only after the settlement is handed to the writer, and have workers repeat unacknowledged reports. The same seed now passes all checks. Replayable with `rungrid day --seed 42 --scale 100`; the same seed twice gives identical output.

**The last overspend.** For a while every ×100 run ended with one West settlement exceeding its hold by 5 credits (`OverrunDebtMax`; R1 held because the tenant had other credits). A worker that died and came back later reported finishing *when it returned*. That report is normally stale, but a restarted region gives recovered runs a fresh liveness clock, so after West's 10-minute outage one such report matched its attempt and was billed 5 minutes past the 3× limit. **Fix:** cap every claimed end at the attempt's stop limit (`TestSettlementNeverExceedsStopLimit`). The same seed now shows 0 in both regions.

**Other defects found by running, not by reasoning:** the audit's own transfer check was wrong (it flagged a normal in-flight balance); a booker's own running runs on its booked slots produced an R9 shortfall at scale 20; and the credit ping-pong in §16. **Found by review only:** the cross-region transfer ordering hole (§11), and two crash-recovery bugs. (1) A run started inside the unflushed window came back from a crash with its old attempt number and was started again with the same one, so the old worker's report could settle the new attempt early; fixed by adding the incarnation to the fence and stopping unknown workers at restart. (2) A lost attempt was billed up to the restart time, charging for the region's downtime; fixed by billing to the last heartbeat the region observed. Tests crash and rebuild a region from an in-memory copy of its database (`TestRecoveryFencesAttemptLostInCrash`, `TestLostAttemptBilledToLastHeartbeatSeen`); each fails with its fix removed.

**What I would alert on in production:**
- Global credit sum ≠ 0, or `TRANSFER` non-zero for longer than N minutes (stranded credits).
- Oldest unflushed posting, spool depth, and the age of the oldest unacknowledged settlement.
- Any tenant with a negative lease or a hold older than its run's expected life.
- "Refused for credits while the tenant's global balance is positive" (lease imbalance), per tenant and per region.
- Wait for capacity p99 above 8 minutes (aging threshold), and refusals by reason.
- Stale-report and duplicate-report ratios; presumed-lost rate per worker pool (a spike means a bad pool, and the free-restart cost of it).
- Concurrency breaches, pre-emptions per hour, link flaps and the length of the current partition.

---

## 18. Scope decisions

**What I went deep on** (because the brief says the subject is the join between scheduling and billing): the credit path end to end: hold, top-up, meter, settle, release; the double-entry ledger and its audit; leases for credits, concurrency and restart quota; fencing, idempotency and acknowledge-after-hand-off; crash recovery from the database; the abuse hunt with before/after seeds; throughput with measured bottlenecks.

**What is plain on purpose:** the scheduler is four FIFO classes with aging, as the brief's advice suggests. No bin-packing, no preference for region, no pre-emption by priority.

**What I cut or simplified, and what that means:**

| Cut | Effect on what is claimed |
|---|---|
| **Both regions run in one process on one simulated clock.** | Exact replay from a seed is possible; real asymmetric network failures, clock skew and a second process crashing independently are **not** exercised. "Kill a service copy" drops one region's memory and rebuilds it from its database. |
| **The database is never killed; tables are unlogged on tmpfs.** | "Durable" in this build means "accepted by Postgres". Real durability cost and database failure modes were not measured. |
| **The local spool is modelled in memory** (survives a simulated service crash). | The R6 story is true to the design but not tested against a real crash during a ledger outage. A real spool is a write-ahead file. |
| **The database writer does not retry, and acknowledgement is at hand-off, not commit.** On an error (including a duplicate charge rejected by the unique index) the writer records it and stops; the audit reports it. | A transient failure would end the day's writes, and settlements after it would still be acknowledged. A real writer retries and acknowledges after commit. |
| **Admission is acknowledged before it is durable.** | Up to 15 simulated seconds of admissions can vanish in a crash (no credit effect). |
| **No queue spill-over between regions.** A run queued in East never moves to West; routing happens only at admission. The `Forwarded` state exists in the model and is unused. | Utilisation and R4 would be better with it; it is the second item in §19. |
| **The transfer-ordering test asserts on the state a crash would leave**, for credit transfers only. | The concurrency-allowance transfer uses the same ordering with no test of its own. |
| **No cross-region transfer reclaim.** Credits stranded in `TRANSFER` are detected, not recovered. | Needs an operator step today. |
| **No booking cancellation or release, no refunds, no top-ups, no authentication.** | Product decisions the brief does not specify. |
| **The UI has no automated tests.** I checked it by eye in a browser on a seed-42 demo run, and through its JSON feed and control endpoints. | It is one HTML page. A layout regression would not be caught by `go test`. |
| **The two-hour partition was not run as a scenario** (the UI can). | §11's two-hour analysis is from the mechanism. |

---

## 19. What I would do with another week

1. **Make the failure model real.** Run each region as its own process with an actual network link I can sever, a write-ahead spool file instead of the in-memory one, a retrying database writer, durable acknowledgement of admissions, and database kills in the chaos schedule. This closes the largest gap between what I claim and what I tested, and it is where I would expect to find bugs, because the seed-based simulator cannot see them.
2. **Spill-over and proactive lease rebalancing.** Let a queued run move to the other region when its wait approaches the limit and the other region has capacity; move credit and concurrency allowance toward demand *before* a partition rather than only on shortage. This directly lowers the refusals the lease design costs (the main honest-tenant cost across §10 and §14) and improves R4.
3. **Make recovery and the audit scale.** A `live_runs` table (or partial index) and periodically snapshotted balances so recovery is bounded by live state, not by history, plus partitioning `entries` by day. Without it, 10× turns a restart into an outage (§16), and it is the precondition for splitting the scheduler and the ledger across a network later.
