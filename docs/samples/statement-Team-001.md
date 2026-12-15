# Credit statement: Team-001

**Plan:** Team  
**Period:** one simulated day, 00:00 to end of day  
**Seed:** 42 (the same seed reproduces this statement exactly)  

## Summary

| | Credits |
|---|---:|
| Credits at start of day | 20,000 |
| Used by test runs | -5,452 |
| Used by slot bookings | 0 |
| **Credits at end of day** | **14,548** |
| Credits still reserved for unfinished runs | 0 |

Check: start of day minus used equals what is available at end of day: **yes** (14,548 available + 0 reserved, derived from 2,843 ledger lines).

## What you used

| Resource | Runs charged | Minutes billed | Credits per minute | Credits |
|---|---:|---:|---:|---:|
| Linux+Chrome | 272 | 2,028 | 1 | 2,028 |
| Windows+Edge | 62 | 422 | 2 | 844 |
| macOS+Safari | 39 | 190 | 4 | 760 |
| Real mobile | 24 | 182 | 10 | 1,820 |
| **Total** | | | | **5,452** |

Every run is billed for the minutes it actually ran, measured by us, rounded **up** to a whole minute per run, at the rate above. A booking is billed for its whole window.

## Your runs

| Outcome | Runs |
|---|---:|
| Finished and billed | 397 |
| Not started, **not charged**: waited past max wait | 3 |

## What we did not charge you for

- **12** attempts were lost on our side (a worker stopped responding) and re-run. The first attempt's **32 minutes** were not charged.
- **0** attempts were pre-empted to free a slot for a booking and re-run. **0 minutes** were not charged.
- Credits reserved while a run waited or ran, and then not needed, were returned in full. Nothing is charged for time spent waiting.

## Files behind this statement

- `runs-Team-001.csv`: one line per run (resource, minutes, credits).
- `ledger-Team-001.csv`: every purchase and charge in time order with the balance after each. The last balance is the end-of-day figure above.
- `ledger-Team-001-full.csv`: every credit movement, including holds and moves between the East and West allowances, as paired lines that cancel out. Holds and moves do not change what you have; only purchases and charges do. This is the audit trail.
