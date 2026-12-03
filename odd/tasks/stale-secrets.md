# Feature: secrets that are not used any more

`list`, `doctor` and the TUI say which stored secrets have not been used on this device for a long time, so the owner can remove or rotate them.
Exemption/traceability: no BCDD contract in this repository; the spec is `docs/CLI.md` (list, doctor), `docs/STORAGE.md` § Usage file and `internal/doctor`. No change to the secrets-broker contract: `list --json` already carries `last_used_at`, `created_at` and `updated_at`, from which a client derives the same answer.

## Specs

- S1. User (2026-12-01), from the improvement list: "Aviso de secretos viejos o sin uso: en doctor y list, con la fecha de último uso".
- S2. User chose "90 días (recomendado)": a secret is unused when its last use on this device is more than 90 days ago. The threshold is `QBIT_VAULT_UNUSED_DAYS` (a whole number of days, 1 to 3650; `0` turns the notice off; any other value is ignored with the default kept and `doctor` saying so).
- S3. User chose "Línea informativa (recomendado)": `doctor` reports the unused secrets in a check whose status is `ok`, so they never make the report unhealthy or the exit code 1.
- S4. User chose "Solo si son viejos aquí (recomendado)": a secret never used on this device is unused only when it was saved or last changed (`updated_at`) more than the threshold ago. A fresh device therefore flags nothing that was saved recently, and says "never used here" instead of a date.

## Design

- One predicate, `vault.Unused(e Entry, u Usage, ok bool, now time.Time, days int) (unused bool, since time.Time, never bool)`, in `internal/vault/usage.go`, next to the usage file it reads. `since` is the last use, or `updated_at` when `never`. `list`, `doctor` and the TUI all call it; nothing else decides.
- Data: `usage.enc` only (STORAGE.md § Usage file). It is per device, sealed, never synced and already written by every injected use, so the notice adds no write, no sync round and no new place a name is kept. The audit log is not read.
- Only names, layers and dates are shown. No value, command, directory or session, as today.
- `list` (human): an unused secret's row ends with `unused since 2026-08-12` or `never used here, saved 2026-07-01`, dimmed on a terminal (plain text otherwise, `NO_COLOR` honored), and one line under the table: `N secrets unused for 90+ days on this device (doctor lists them)`. Nothing is added when none is unused. `list --json` is unchanged.
- `doctor`: a check `unused`, status `ok`, detail `none` or `N not used for 90+ days on this device: NAME (layer), ...` (at most 10 names, then `and M more`). It runs only when the vault opened without a prompt, like the grants and usage checks; a locked vault adds nothing. `doctor --json` carries the same check.
- TUI: the Secrets detail pane shows `last used` (date or `never here`) and, when unused, the same words as `list`.

## Tasks

| ID | Specs | Route | Change | Commit |
| --- | --- | --- | --- | --- |
| T1 | S2, S4 | worker | `vault.Unused` and the threshold parser, test-first: used recently, used long ago, never used and recent, never used and old, replaced value (new record id starts with no history), threshold 0, bad values, clock at the boundary | 23f284e |
| T2 | S1-S4 | worker | `list` human marker and footer, `doctor` check `unused`, TUI detail line; tests in en and es, `NO_COLOR`, locked vault, JSON unchanged (schema conformance stays green) | 23f284e |
| T3 | S1-S4 | inline | Docs: `docs/CLI.md` (list, doctor, env var), `docs/STORAGE.md` § Usage file, `docs/TESTING.md`, CHANGELOG `[Unreleased]` | 23f284e |

## Log

- L1. Map (explorer): last use already exists in `internal/vault/usage.go` (`usage.enc`, keyed by record id, written by `exec` and jobs at their end, never synced, issue #62) and is in `list --json` as `last_used_at`. `doctor` statuses are ok, warn and fail; warn and fail make it unhealthy (`internal/doctor/doctor.go:22`). The audit log keeps names in clear and has no rotation, so it is not used here.
- L2. Constraint (AGENTS.md invariants): names and dates only; the notice never reads or prints a value; requester text is not involved.
- L3. T3 built (docs only): `docs/CLI.md` (`list` marker, footer and dimming; the `doctor` check `unused`; `QBIT_VAULT_UNUSED_DAYS` in the environment table; the TUI `last used` line), `docs/STORAGE.md` § Usage file, `docs/TESTING.md` and CHANGELOG `[Unreleased]`. Code as built: `vault.Unused`, `UnusedDays` and `EnvUnusedDays` in `internal/vault/usage.go`; the `list` marker and footer in `internal/cli/secrets.go` (`list.unused_*` ids, en and es); the `unused` check in `internal/cli/doctor.go`, which shows `ok unused none` on a healthy vault; `tuiSecretAt` in `internal/cli/tuibackend.go` fills `last used` and the unused note of the TUI Secrets detail. The TUI strings are English only because the TUI has no locale.
- L4. Native review approved (review-a2a44beaab18b004). Closed: the TUI note is the English text of the same catalog entry as `list` (`unusedText`, one day format `unusedDay`), and the TUI shows a last use only when the predicate can read it, so it never contradicts "never used here".
