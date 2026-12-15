# Credit statement: Enterprise-001

**Plan:** Enterprise  
**Period:** one simulated day, 00:00 to end of day  
**Seed:** 42 (the same seed reproduces this statement exactly)  

## Summary

| | Credits |
|---|---:|
| Credits at start of day | 500,000 |
| Used by test runs | -71,836 |
| Used by slot bookings | -1,440 |
| **Credits at end of day** | **426,724** |
| Credits still reserved for unfinished runs | 0 |

Check: start of day minus used equals what is available at end of day: **yes** (426,724 available + 0 reserved, derived from 41,789 ledger lines).

## What you used

| Resource | Runs charged | Minutes billed | Credits per minute | Credits |
|---|---:|---:|---:|---:|
| Linux+Chrome | 4,212 | 27,938 | 1 | 27,938 |
| Windows+Edge | 880 | 5,715 | 2 | 11,430 |
| macOS+Safari | 541 | 3,627 | 4 | 14,508 |
| Real mobile | 291 | 1,796 | 10 | 17,960 |
| Slot booking (whole window, used or idle) | 1 | 360 slot-minutes | per slot rate | 1,440 |
| **Total** | | | | **73,276** |

Every run is billed for the minutes it actually ran, measured by us, rounded **up** to a whole minute per run, at the rate above. A booking is billed for its whole window.

## Your runs

| Outcome | Runs |
|---|---:|
| Finished and billed | 5,940 |
| Not started, **not charged**: waited past max wait | 59 |

## What we did not charge you for

- **98** attempts were lost on our side (a worker stopped responding) and re-run. The first attempt's **227 minutes** were not charged.
- **0** attempts were pre-empted to free a slot for a booking and re-run. **0 minutes** were not charged.
- Credits reserved while a run waited or ran, and then not needed, were returned in full. Nothing is charged for time spent waiting.

## Files behind this statement

- `runs-Enterprise-001.csv`: one line per run (resource, minutes, credits).
- `ledger-Enterprise-001.csv`: every purchase and charge in time order with the balance after each. The last balance is the end-of-day figure above.
- `ledger-Enterprise-001-full.csv`: every credit movement, including holds and moves between the East and West allowances, as paired lines that cancel out. Holds and moves do not change what you have; only purchases and charges do. This is the audit trail.
