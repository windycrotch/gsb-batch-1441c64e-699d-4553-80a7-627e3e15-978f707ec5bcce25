# A replay returns the bytes of the first answer, not a rebuilt one

An idempotent request stores its answer in `idempotency.response` as JSON, and a repeat is answered from there. The answer used to be rebuilt for the first
request and stored as a `jsonb` value for repeats: `jsonb` reorders keys and drops `[]`/`null` subtleties, so the first answer and its replay differed byte for
byte even though they said the same thing. A client that compares the two, or that parses the first answer's field order, would see a change that never happened.
The column is `text` now and the byte slice that is written for the first request is the one returned for it and for every repeat.

The same reasoning fixed two more things on the write path:

* A command's answer is built inside the transaction that writes it (`Change.Response`), and that byte slice is returned to the first caller as well. Only the
`Idempotent-Replay` header and the `ETag` differ between a first answer and a repeat.
* A replay is looked at *before* the request is validated (`ReplayOf`, outside the lock). A cue time that has passed, or an asset that was deleted after the
first answer, must not turn a retried request into a refusal: a repeat is a repeat. The lock is still what decides who wins when the same key arrives twice at
once, so the open read is only the fast path.

Times come back from PostgreSQL in the process's local zone by default, so the same schedule serialised with `+08:00` on one machine and `Z` on another. The
connection is made to read `timestamptz` in UTC, so the JSON an operator sees and the bytes an idempotent answer keeps do not depend on where the service runs.

See [[commands-edit-the-schedule]] for why the write is an edit of the schedule at all.
