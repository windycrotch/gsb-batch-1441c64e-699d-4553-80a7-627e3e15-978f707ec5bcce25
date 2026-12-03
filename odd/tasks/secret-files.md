# Feature: secrets that a tool reads from a file

`exec` (CLI, `secret_exec`, `secret_exec_start`) can hand a stored secret to the command as a path to a private file instead of an environment value, for tools that only read a credential from a path: `ssh -i`, `GIT_SSH_COMMAND`, `KUBECONFIG`, `GOOGLE_APPLICATION_CREDENTIALS`, `.npmrc`, AWS shared credentials.
Exemption/traceability: the spec is `contracts/secrets-broker/v1/CONTRACT.md` (exec input), `docs/CLI.md` § Exec, `docs/THREAT_MODEL.md` and `internal/runner`. Moves "File injection" out of `docs/ROADMAP.md` § v2 candidates.

## Specs

- S1. User (2026-12-01), from the improvement list: "Credenciales como archivo (SSH, kubeconfig): sin texto plano en disco".
- S2. User chose "Archivo privado temporal (recomendado)": the value is written to a file only the user can read, which lives while the command runs and is then overwritten and removed; anything a crash leaves is removed at the next start. Same on Windows, Linux and macOS.
- S3. User chose "Agregarlo al escribir el archivo (recomendado)": when the stored value does not end with a newline, the file gets one. How values are stored does not change.

## Design

- **Input.** CLI: `--secret-file ENV=NAME` (repeatable, next to `--secret`); the child gets `ENV=<path>`. Broker: each `secrets[]` item may carry `"as": "file"` (default `"env"`); `from` is then the env var that holds the path. Additive, same contract major; a capability row `secret_files: 1`. Every rule that applies to an injected value applies unchanged: grants, `binaries`, sensitive (once only), dumpguard (which already sees the env name, so `cat $KUBECONFIG` is refused like `echo $TOKEN`), output redaction, audit (names only, plus `as: file`).
- **Where.** `<vault home>/run/<random 128-bit hex>/<n>` (the name is a counter, never the secret's name). The run directory is created owner-only (`perm.EnsureDir`: 0700, or a protected DACL for the user on Windows); each file is created owner-only (`perm.EnsureFile`: 0600 or the same DACL) before its bytes are written, so there is never a moment it is readable by others.
- **Content.** The stored bytes, plus `\n` when they do not end with one (S3). Nothing else is changed.
- **Life.** Written after every check passed and right before the child starts; when the command ends (exit, timeout, cancel, job stop, job shutdown, server end), after the process tree is killed: each file is overwritten with zeros, synced, removed, then the run directory. Removal failures are retried once and then left for the sweep; they never change the command's exit code or output.
- **Sweep.** Every command that opens the vault removes `<home>/run/*` directories older than the longest job (`timeout_ms` cap) plus a margin, and any whose owning process is gone; `doctor` reports leftovers (`run`, warn) so a crash is visible.
- **Limits.** Same 64 KiB value cap; at most 8 files per command; a `from` that is not a valid env name, or one used twice (as env and as file), is refused before anything is written.
- **Not in this version.** A memory-only file on Linux (memfd) and named pipes (many tools read the file more than once); SSD wiping guarantees. Stated in THREAT_MODEL as a new row: the value is on disk, owner-only, for the life of the command; a power loss leaves it until the next start.

## Tasks

| ID | Specs | Route | Change | Commit |
| --- | --- | --- | --- | --- |
| T1 | S2, S3 | worker | `internal/runner`: `Spec.Files` (env name → secret), the private run dir and files, write right before start, wipe and remove after the tree is gone on every end path, the sweep; tests first incl. kill/timeout/cancel, Windows DACL and POSIX modes, crash leftover swept, no `TESTSECRET_` left anywhere under home after every path | 2be59be |
| T2 | S1-S3 | worker | CLI `--secret-file`, broker `as: file` for `secret_exec` and `secret_exec_start`, schema + capability `secret_files: 1`, dumpguard and redaction over file names, audit `as: file`, `doctor` check `run`; contract conformance tests and the leak battery extended | 7292edb |
| T3 | S1-S3 | inline | Docs: CONTRACT.md, CLI.md § Exec, AGENT_INTEGRATIONS + `internal/hosts/skill/SKILL.md`, THREAT_MODEL (new row), STORAGE.md (`run/`), ROADMAP (moved), CHANGELOG | e4f401d |

## Log

- L1. Map (explorer): values reach the child only through `runner.Spec.Env` (`internal/runner/runner.go:65`); the CLI and broker share `prepareExec`; the broker schema has `additionalProperties: false`, so the new field is a contract change with conformance tests; `normalize` trims the trailing newline of stored values (hence S3); `perm.EnsureDir`/`EnsureFile` already set owner-only modes and DACLs; there is no startup sweep today (THREAT_MODEL R22), so this feature adds one.
- L2. User chose the private temporary file over memfd or pipes, and adding the trailing newline at write time.
- L3. Constraint (AGENTS.md invariants): no value reaches the agent; the path is not a secret but the file is; every new test uses `TESTSECRET_` fixtures and the leak battery must prove nothing is left under the vault home after each end path.
- L4. T1 (`2be59be`) and T2 (`7292edb`) built. Deviations from the design: (a) reading a secret file is refused by a reader-program check in `internal/cli/execfiles.go` (`fileReadRefused`, the `cat|base64|cp|Get-Content|...` list, as `dump_command` / `value_print`), not by a pattern in `internal/dumpguard`, which has no rule for a variable that holds a path; (b) the sweep goes by directory modification time only (70 minutes, `runSweepAge`), with no check of whether the owning process is alive; (c) the sweep runs when `openSession` opens the vault but not from `openSessionQuiet`, so `doctor` (read-only) can still report leftovers as the `run` check.
- L5. Shipped in v1.8.0 (PR #73, merge 8681541). Review notes fixed in 2e934e3 (cleanup failure reported and audited, env,file audit value, one stale-run-dir rule) and f885afe (cleanup failure after a failed write).
