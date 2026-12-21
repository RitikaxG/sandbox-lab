# L2 sources

| Source | The one thing it taught | Decision it changed |
| --- | --- | --- |
| Kleppmann, [*Designing Data-Intensive Applications*](https://dataintensive.net/), 1st ed., ch. 7 "Transactions" (atomicity, handling errors and aborts, read committed, lost updates, write skew and phantoms) | A rollback undoes only what is inside the database, so a retry repeats everything outside it (a container, an email). When two requests check a rule and then write, waiting helps only if it happens before the read: lock first, then read. | |
