# Which isolation level stops which problem?

Thu 2026-12-24. Predictions by Ritika, written before the run. Script: `isolation_levels.py` (by Claude).

## Predictions (Repeatable Read; not scored)

Not scored: Repeatable Read had not been explained before the predictions were asked.

| Run | Her prediction | Her reason |
| --- | --- | --- |
| 1. Counter at 1, two `+1`s, plain `SELECT` | ends at 2, no error, one update lost | B overwrites A's write |
| 2. Two doctors go off call, plain `SELECT` | nobody on call | different rows, plain `SELECT`: both run at once, both see 2 |
| 3. Two doctors, `FOR UPDATE` | Bob waits, sees 1, stays | |
| 4. Limit of 3, user has 2, two creates, plain count | 3 sandboxes, the second insert gets an error | |

## Results (OBSERVED, PostgreSQL 14.18, macOS; one pass per case)

Rerun: `python3 isolation_levels.py` (needs `initdb`, `pg_ctl` and `psql`; starts and removes its own Postgres).

| Run | Read Committed | Repeatable Read | Stopped by Repeatable Read? | Prediction |
| --- | --- | --- | --- | --- |
| 1. Counter, plain `SELECT` (lost update) | 2, no error: one update lost | B waits, then error `40001`; counter 2, only A's update counted | yes, by refusing B | wrong (the error) |
| 2. Doctors, plain `SELECT` (write skew) | nobody on call | nobody on call, no error | **no** | right |
| 3. Doctors, `FOR UPDATE` | Bob waits, sees 1, stays | Bob waits, then error `40001`; Bob still on call | the lock already did; now Bob gets an error instead of a fresh read | wrong |
| 4. Limit of 3, plain count (phantom) | 4 sandboxes | 4 sandboxes, no error | **no** | wrong |

**What the four share:** at Repeatable Read, Postgres refused a transaction only when it wrote or locked a row that another
transaction had changed and committed after its snapshot. It did not check whether a rule read from the snapshot still held.

After `40001` the whole transaction must be run again from its first read; that is the error the retry piece handles.

## After `40001`: what do you retry? (OBSERVED, same script, cases 5 and 6)

Balance 10; A costs 3, B costs 4; 3 is right. At Repeatable Read, B's first write is refused with `40001` in both cases.

| B's retry, in a new transaction | Error on the retry | Final balance |
| --- | --- | --- |
| only its old write, "set balance to 6" | none | **6**: A's charge is lost |
| the whole transaction, from the read | none | **3** |

A new transaction takes a new snapshot, and Postgres can't tell that the 6 was worked out from an older read. So a retry must
start from the read.
