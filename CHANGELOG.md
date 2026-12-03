# Changelog

All notable changes to QBit Vault. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [1.8.2] - 2026-12-03

An agent working outside a repository can be allowed a secret for its session again, instead of asking before every command.

### Changed

- Outside a repository, where `Always: in this project` cannot apply, the agent's permission questions (`secret_request` and `secret_manage` replace) offer `Session: until the agent restarts (max 12h)` again, so a global secret is not asked for before every command of the same session. `Once` stays preselected; inside a repository and for sensitive secrets nothing changes.

## [1.8.1] - 2026-12-02

`init` and `sync` now suggest the Pi / Gentle Shell extension 0.2.4. The README says which option the permission dialog preselects (Session, when it is offered; it said Once).

### Security

- `qbit-vault-pi` 0.2.4 (`pi-v0.2.4`; `odd/tasks/audit-2026-12.md`): the paste interception also guards input from another Pi frontend (`source: "rpc"`, typed by the user in an IDE or desktop app); only text injected by other extensions stays unguarded. The write guard now checks every form of edit input Pi's edit tool accepts: `edits` as an array, as one object or as a JSON string (an unparseable string is checked as written text), and top-level `newText`; an unsupported shape blocks the edit as unchecked.

## [1.8.0] - 2026-12-02

The stable version after a full audit (`odd/tasks/audit-2026-12.md`): secrets handed to a command as a private file, a notice for secrets not used any more, and every audit finding fixed. **Upgrading a sync server behind a reverse proxy: set `QBV_SERVER_TRUST_PROXY=1`** (the compose files now default to 0).

### Security

Fixes from the full audit before the stable version (`odd/tasks/audit-2026-12.md`; no blocker found).

- `restore` no longer brings back a previous value that had expired in the snapshot (A1).
- The dump guard refuses every `/proc/<pid>/environ` form (`*`, `[0-9]*`, `$PPID`) (A3).
- More names that change how a child starts are refused as injection targets (`GIT_SSH_COMMAND`, `PYTHONPATH`, `NODE_PATH`, `JAVA_TOOL_OPTIONS`, `IFS`, the dynamic-loader `LD_*` variables and more), and the broker now refuses them too, like the CLI (A4).
- Sync server: a device id can belong to one account only, a device that logged out is reported as revoked, and a plain `http://` public origin for a non-loopback host is refused at startup (A6, A13, A14).
- `QBV_SERVER_TRUST_PROXY` defaults to 0 in the compose files: set it to 1 only behind a reverse proxy that sets `X-Forwarded-For` (A5). **Upgrading a server behind a proxy: set `QBV_SERVER_TRUST_PROXY=1`.**
- The server image `:latest` tag moves only on stable releases; base images are pinned by digest, and the image is built on every pull request (A2, A7, A8).

### Added

- Secrets as files (`odd/tasks/secret-files.md`). `exec --secret-file ENV=NAME` and `as: "file"` on a `secret_exec` / `secret_exec_start` secret hand the command the path of a private temporary file that holds the value, for tools that read a credential from a path (`ssh -i`, `KUBECONFIG`): owner-only under `<home>/run/`, written right before the command starts, overwritten and removed when it ends, a trailing newline added when the value has none. Every exec rule applies (grants, binaries, dump guard, redaction, audit with `as`); reading the file with `cat` and the like is refused. Leftovers of a crash are swept by the next command that opens the vault and shown by `doctor` (`run`). Capability row `secret_files: 1` (additive, same contract major). Details: `docs/CLI.md` § Exec, `docs/STORAGE.md` § Run directory, `docs/THREAT_MODEL.md` R26.
- Unused-secrets notice (`odd/tasks/stale-secrets.md`). A secret not used on this device for more than 90 days is marked in human `list` (`unused since <date>`, or `never used here, saved <date>` for one never used here and saved or changed that long ago) with a one-line count under the table, dimmed on a terminal and plain with `NO_COLOR`; `doctor` gains an informational `unused` check (always `ok`, at most 10 names); and the TUI Secrets detail shows `last used`. The threshold is `QBIT_VAULT_UNUSED_DAYS` (1 to 3650, default 90, `0` turns it off). It reads only the per-device usage file and shows names, layers and dates; `list --json` is unchanged.

## [1.7.0] - 2026-12-01

Dialogs that say at a glance what they ask for (`odd/tasks/dialog-emphasis.md`, PR #70): the action, the credential and where it is saved stand out in every dialog, in English and Spanish. No format, contract or security change: the same values stay out of the dialogs and the same refusals apply.

### Changed

- Dialogs say at a glance what they ask for (`odd/tasks/dialog-emphasis.md`, artboard `design/dialog-emphasis/02-bold-grid.html`). The heading is the action (`Save a secret`, `Save N secrets`, `Allow use of a secret`, `Unlock the vault`, `Create the vault passphrase`; Spanish too), and the rows that name the credential and where it is saved stand out: on Windows a 4 px bar and a larger Semibold value, a project in blue and `all projects` in amber, always with its words; the unlock dialog adds a `Needed for` row when an agent asked for a named credential. The terminal uses ANSI bold only on a terminal and when `NO_COLOR` is unset, kdialog bold, zenity and osascript a `>>` marker with the value in quotes. The Windows primary button is `#1C6E9E` (white text on the former `#2E9BE0` was about 3:1). Only names, labels and fixed text are emphasized; the requester's text stays escaped and no value is ever shown.
- The permission questions are the same grid in every backend: `Who`, `Secret` and `Saved in` emphasized (project blue, `all projects` amber), `Why`, then the question. This covers the agent's request (`How long may the agent use it?`), `grant` (`Scope`, `Grant it?`) and the question after `set --grant` (`Allow agents to use it right away?`); English and Spanish. A backend with no grid keeps the one-sentence question. On Windows the terminal prompt puts the console in virtual terminal mode only when bold is written (`NO_COLOR` unset) and restores the previous mode when it ends.
- Human `list` keeps two unlinked layers that share a label as two sections (they were merged into one): each section is keyed by the layer's id, which `vault.Entry` now carries and no JSON output shows. `--json`, the broker list and the TUI are unchanged.

## [1.6.0] - 2026-12-01

How credentials are tied to their repository (`odd/tasks/project-identity.md`, PRs #67 and #68): a project layer whose folder now holds another repository is paused instead of handing its secrets to it, `list` is grouped by layer, a moved folder gets a relink hint, and the same value stored in another layer is named when you save it. A vault written by 1.6.0 opens with 1.5.0 (no format change).

### Added

- **Origin pause** (`docs/PRD.md` R-LAYER-06, `docs/STORAGE.md` § Layers, THREAT_MODEL R18). A project layer remembers the origin remote its repository had when it was created. When the repository at that root now has another origin, or none, the layer is paused on this device: its names do not resolve and never fall back to the global value, nothing is written into or moved out of it (`set`, `request`, `manage`, `grant`, `revert`, `prompt` and `import` refuse before any question; `import --from-export` right after the passphrase opens the file), and the `project` grants bound to that root do not apply. Removing a secret is still allowed. `exec` and `check` answer `grant_required` with a fixed hint that tells the agent to ask the user to run `qbit-vault accept-origin` (contract v1 keeps its refusal types); the broker list's `grant_note`, human `list` (`(paused: repository changed)` and a stderr hint) and the TUI say the same. A layer without a stored origin, or whose repository folder is gone, is never paused.
- `qbit-vault accept-origin [DIR]`: use the project secrets of a paused layer again. User-only, confirmed through the prompt backend (`not_model_callable` without one); it drops the layer's grants before storing the new origin, and changes nothing when the origin changed again after the question. Audited as `relink` with `detail: "origin accepted"`.
- Relink hint: in a repository without a layer of its own, human `list` suggests `qbit-vault relink <old root> .` on stderr when exactly one layer with the same origin points at a folder whose `.git` is gone. It never relinks by itself.

### Changed

- Human `list` prints one section per layer: global, this repository (`project <label> (this repository)`), other projects by label, unlinked layers last, names sorted inside each; per-layer markers move to the section header. `--json`, the broker list and the TUI are unchanged.
- The same-value dialog (issue #62) also compares a typed value with the secrets of every other linked layer and names them with their layer (`NAME (global)`, `NAME (project <label>)`). When those are its only findings it closes with "Save it here too?" and "Save anyway" is preselected; otherwise "Cancel" stays preselected. Names only, never a value.

### Known limits

- The pause guards against another repository at a reused path, not against whoever can write the repository's `.git/config` (an agent can): writing the stored origin back makes the layer current again, and the per-record grants still apply. The origin travels with sync, so accepting it on one device can pause the layer on another whose checkout keeps the old remote; accept there too.

## [1.5.0] - 2026-11-24

Issues #60 to #65 and the dialog window (`odd/tasks/actionable-refusals.md`, `odd/tasks/issues-61-65-dialogs.md`): actionable refusals, tool input limits, progress while a locked vault waits, dialogs in English and Spanish with a minimize button and a Show/Hide toggle, long commands as background jobs, value-free diagnostics, a recoverable previous value and the last use of a secret. The security decisions do not change: the same commands are refused before any process starts. A vault written by 1.5.0 still opens with 1.4.1 (see the compatibility notes below).

### Added

- The Windows and WSL dialog (the one qbit-vault draws itself) has a minimize button and a reveal toggle. A minimized dialog stays in the taskbar and comes back in front with the focus in the input; the prompt timeout is unchanged. Every masked input (secret, passphrase, each secret field of a form) has a **Show** / **Hide** button that shows the typed value while it is on; it is off every time a dialog opens, visible fields have none, Enter and the initial focus are unchanged, and the value still leaves only through the private stdout pipe. zenity, kdialog and osascript are unchanged.
- Refusals carry fixed, value-free guidance (CONTRACT.md § Refusals): `hint` on every refusal type (what to do next), and on `dump_command` a `rule` (`environment_dump`, `value_print`, `value_encode`, `network_argument`, `encoded_script`, `custom_rule`) and, when known, the `segment` of the pipeline that matched. They never hold a value, the command, a pattern's text or a path. `grant_required` tells apart "no grant" from "a grant exists but does not apply here".
- Dialogs in the language of the agent's conversation (issue #63): English and Spanish, from qbit-vault's own catalogue (`internal/prompt/i18n`). `secret_request`, `secret_list`, `secret_exec` and `secret_manage` take an optional `locale` (BCP 47, such as `es-ES`); without it the language is `QBIT_VAULT_LOCALE`, then the system locale (`LC_ALL`, `LC_MESSAGES`, `LANG`; on Windows the user's first preferred display language), then English. The agent picks only the language and never supplies dialog text; secret names, scopes, layers and the agent's `reason` are never translated; an unknown or malformed tag is ignored and never shown. The `capabilities` response has a `dialog_locale: 1` row (version stays `1.1`), CONTRACT.md has a Dialog language section, and the agent skill asks the agent to send `locale` and write its reason in the same language. The commands you type follow `QBIT_VAULT_LOCALE` and the system locale.
- Background jobs for commands that outlast the host's request timeout (issue #64, `odd/tasks/issues-61-65-dialogs.md` L11). The MCP server has three more tools: `secret_exec_start` takes exactly the input of `secret_exec` and returns a job id as soon as the command has started; `secret_exec_status` takes the job and `wait_ms` (0 to 50000, a long poll that returns early when the job ends) and returns the state (`running`, `exited`, `timed_out`, `stopped`), the exit code, and the redacted `stdout` and `stderr` produced since the previous call, each output once; `secret_exec_stop` kills the job's whole process tree. The unlock dialog, grants (a `once` grant is spent at start), the dump guard, the binary rules, injection, redaction and the audit log are the code of `secret_exec`, not a copy. Jobs live in the memory of the `qbit-vault mcp` process (no daemon, no file) and end with it: the host closing stdin, SIGINT, SIGTERM and SIGHUP kill every job's tree first. At most 4 jobs run at once; an ended job's unread result is kept 10 minutes, and at most 8 unread results are kept. A server killed outright on POSIX leaves its jobs' children running (`timeout_ms` does not end them); every other way of ending the server kills them. A value cut short by the end of any command's output (stop, timeout, exit; also plain `exec` and the hooks) is now redacted when at least 4 bytes of it were written, and ordinary output is released at once instead of being held back. Output is redacted before it is buffered, so a value split across chunks or status calls never shows. New: the `capabilities` row `exec_jobs: 1` (only from the MCP server's backend; `broker --op` serves no job op), two fixed hints on `internal` (`too many running jobs`, `no such job`) and the job ops in the contract and its JSON schema. The skill's long-commands section is now: `secret_exec` for a short command, `secret_exec_start` and `secret_exec_status` for anything past about 30 s, the host background job through `qbit-vault exec` as the fallback.
- The `capabilities` response has a `refusal_hints: 1` row, so a host can detect the new fields. The `capabilities` version is now `1.1` (CONTRACT.md: additive changes after the first stable release are published as `capabilities: 1.1`, `1.2`, ...).
- The agent skill has a row per `dump_command` rule and says that an unlocked vault and a valid grant never override the dump guard and that filtering the output does not exempt an earlier pipeline segment; the `secret_exec` tool description mentions `rule` and `hint`.

- `secret_check`, a value-free diagnostic for a rejected credential (issue #62): the eighth MCP tool and the contract op `check` (`broker --op check` serves it too), with the capability row `secret_check: 1` (the version stays `1.1`). For 1 to 16 names, resolved from the working directory like `secret_exec`, it returns per name `layer`, `length` (characters), `empty`, `whitespace`, `multiline`, `placeholder` (a short fixed list: `change-me`, `todo`, `xxx`...), `looks_like` (`email`, `url`, `jwt`, `pem`, `uuid`, `hex`, `base64`, `number` or `text`, a guess from the shape only) and `same_as` (the other names of the call with an identical value). Never a value, a part of one, a hash or a checksum. It needs the grant `secret_exec` would accept for every name, evaluated without consuming anything (a `once` grant is not spent; a sensitive secret can be checked only while an unused `once` grant exists); one name without it makes the whole call `grant_required`, and equality is computed only after every name passed. One `check` audit record per call. The skill's "When a service rejects the credential" now runs it on every secret the failed call used, identifiers included, tells the user what it shows and replaces only the secret the evidence points to. THREAT_MODEL L44 and R23 state what a check discloses and why that is accepted.

- A warning before saving a suspicious value (issue #62): when the value the user types for `set`, a `secret_request` (the whole form) or a `secret_manage` replace equals the value it replaces, the value of another secret in the same layer or another field of the same form (visible text fields included), the user is asked once, naming the secrets and never showing a value or a length, whether to save anyway (`Cancel` is preselected). Declining stores nothing and is reported as any declined capture is (`user_declined` to the agent, with the usual cooldown); the agent is never told which secret matched. English and Spanish, from the catalogue. The quotes and invisible-characters question still comes first. Keeping the previous value of a replace and recording the last use are not part of this change.

- The previous value stays recoverable for 7 days (issue #62). Replacing a stored value (`set`, `secret_manage replace`, an import of a file) keeps the value it replaced inside the same encrypted record, one level, and `qbit-vault revert NAME` swaps it back (so it can be undone); the agent can only propose it with the new `secret_manage` action `revert`, which the user confirms in a dialog (English and Spanish) that names the secret and when it was replaced, never a value. `secret_list` and `list`/`describe` show `previous_until`; the capability row is `value_revert: 1`; the hooks' guards redact a recoverable previous value; a revert gives the record a new id and drops its grants. Additive, same schema: v1.4.1 opens the vault, backups and synced versions and drops the previous value of every record of the vault on any save, because it rewrites the whole body; the export file does not carry it. The skill proposes a revert when a replace did not fix a rejected credential.

- The last use of a secret on this device (issue #62): `secret_list`, `list` and `describe` show `last_used_at`, `last_exit_code` and `last_ok_at` (the last time a command that had it injected exited 0), so an agent can tell "worked before" from "never worked". It is kept in a new local, encrypted file, `usage.enc`, next to the vault: an `exec` still never writes `vault.enc`, and the file is not synced, exported or in backups. A failure to read or write it never changes a command's output or exit code. Known compatibility note: v1.4.1's `uninstall --purge` refuses a home that holds `usage.enc` (`it does not look like a vault home`; it fails safe): purge with the current version or delete `usage.enc` first. Capability row `last_use: 1`; `doctor` checks the file and `uninstall --purge` removes it.

### Changed

- `exec` says which layers it searched when a name is not found, on the terminal only: `error: NAME is not stored (searched: project <label>, global)` or `(searched: global; no project applies here)`. The JSON refusal keeps its fixed message and hint (no label, no path).
- The skill, `docs/AGENT_INTEGRATIONS.md` and `docs/CLI.md` state the real limit of a long `secret_exec` call (the client's own request timeout; `timeout_ms` only bounds the command) and the supported route for a longer job: `qbit-vault exec` as the host's background job under a project grant, with no `--session`. The skill no longer leaves agents to detach jobs with `setsid`/`nohup`.
- A linked Git worktree shares the project of its main clone (issue #64): `list`, `exec`, `grant`, `request`, `manage`, the broker's `cwd` and the MCP server see the main repository's project layer and project grants from a worktree. The link is followed only when it holds in both directions (the worktree's `.git` names `<main>/.git/worktrees/<id>` and that entry's `gitdir` names the worktree back); a planted `.git` file, a submodule, a bare repository or a moved worktree keeps its own project. Git is never run. `--cwd` keeps its meaning (the child's directory and the project that applies). A project layer stored from inside a worktree before this change is keyed by the worktree's path: move it with `qbit-vault relink <worktree> <main>`.
- `qbit-vault exec` no longer needs `--session` (issue #64). Without it only a project grant applies; a secret whose only grant is `once` or `session` is refused `grant_required` with a hint that says it needs `--session <host>:<id>` and that a project grant needs none (nothing is created, widened or consumed, and a sensitive secret still needs a `once` grant, so it cannot run without a session). The audit records such a run as session `cli`. A malformed `--session` is still a usage error, which now states the format; `exec --help` says where a host's id comes from.
- The `dump_command` message carries the rule phrase: `the command is refused while secrets are injected: <phrase>` (for example `it lists or reads the environment`).

### Fixed

- The MCP tool inputs advertise the limits the broker enforces (issue #61): `secret_exec` lists 1 to 16 names and is never `null`, `command` is 1 to 16384 characters, `timeout_ms` is 1000 to 3600000 and `shell` is one of `auto`, `sh`, `bash`, `cmd`, `pwsh`; `secret_request` takes 1 to 8 `fields`; `secret_manage` lists its four actions. A call outside them is answered at the tool boundary with an error naming the field and the limit. A test keeps the tool schemas equal to the wire schema. The broker's own refusals are unchanged.
- `secret_list` and `secret_exec` send `notifications/progress` while they wait, like `secret_request` and `secret_manage` already did, when the client gave a progress token (issue #65). A locked vault that asks its passphrase no longer lets a client that resets its timeout on progress give up at 60 s. Their texts are `Waiting for the vault to be unlocked.` and `Waiting for the vault to be unlocked or for the command to finish.`.

## [1.4.1] - 2026-11-12

Polish after 1.4.0 (`odd/tasks/polish-1.4.1.md`). Fixes only; no new feature. The Pi extension is `qbit-vault-pi` 0.2.3 (`pi-v0.2.3`).

### Fixed

- A release signature that cannot be downloaded is no longer reported as "not signed". `qbit-vault update` says `could not download the signature of the release <version>: <reason>; nothing was changed` and `install.sh` / `install.ps1` say `... nothing was installed`, with a fixed reason (`server answered <code>`, `timed out`, `request failed`; never the URL). A release with no `.minisig` (not listed, or 404) and a signature that does not verify keep their messages, and nothing falls back to the SHA-256 alone.
- `qbit-vault update` shows what the `sync` it runs printed (host lines, the Codex `/hooks` trust notice) after its `updated ...` line. A `sync` failure is still a stderr note with exit 0; `--json` is unchanged.
- `qbit-vault-pi` 0.2.3: with a qbit-vault older than 1.4.0 (which does not know `grants --no-prompt`) the footer shows `🔐 update qbit-vault` instead of nothing and the extension notifies once `qbit-vault-pi needs qbit-vault 1.4.0 or newer; run 'qbit-vault update'`. It never retries without `--no-prompt`, so it cannot open the unlock dialog.
- `scripts/install_test.ps1` passes under Windows PowerShell 5.1 started from PowerShell 7 with its module path inherited: the test runner no longer calls `Get-FileHash` (`install.ps1` already hashed through .NET).
- Tests: cancelling the unlock dialog of `secret_exec` and `secret_list` is the plain retryable `vault is locked`; the `install_test.sh` check of an older release without minisign now counts its result.
- Docs: the Codex section of `docs/AGENT_INTEGRATIONS.md` says plainly that the Windows hook shell (`commandWindows` through PowerShell) is not verified in a live Codex session.

## [1.4.0] - 2026-11-12

Signed releases: `checksums.txt` is signed with Minisign (key BAC5F0F9E8487D3C). `qbit-vault update` requires the signature; the one-line installers verify it when `minisign` is installed and print the command to verify it by hand when it is not.

### Changed

- `secret_exec` and `secret_list` open the unlock dialog too (`odd/tasks/unlock-zero-friction.md` S2). On a locked passphrase vault they ask the passphrase in the same `Vault passphrase` dialog as `secret_request` (`<Requester> wants to use <NAME>. Unlock the vault to continue.` for `secret_exec`, `<Requester> needs the vault. Unlock it to continue.` for `secret_list`), through the same one-dialog-at-a-time gate and the call's own cancel, audit the `unlock`, and then run as usual (unlocking never grants: `secret_exec` still needs its grant). A wrong passphrase or a cancel is the retryable `vault_locked` and the message no longer sends anyone to a terminal; only when no dialog could be shown (no prompt backend, or `QBIT_VAULT_NO_PROMPT_UNLOCK=1`) the message says so and names `qbit-vault unlock`. `secret_request` and `secret_manage` are unchanged and the hooks still never ask.
- No message tells you or the agent to run a command in a terminal for a locked vault unless no dialog could be shown (`odd/tasks/unlock-zero-friction.md` S3-S5). The agent skill says to call a QBit Vault tool (for example `secret_list`), which opens the unlock dialog, for `output withheld … (vault locked)` and for an edit that could not be checked; the `user-prompt` hook's locked warning now reads `qbit-vault could not check this prompt for secrets (vault locked); a QBit Vault tool call such as secret_list opens the unlock dialog` (the hooks themselves still never open a dialog). `qbit-vault-pi` 0.2.2 (tag `pi-v0.2.2`) reports a locked vault as `vault is locked; QBit Vault asks for the passphrase when a tool or a /vault command needs it`, and its footer refresh runs the new hidden `qbit-vault grants --no-prompt`, which never opens a dialog.

### Added

- Minisign-signed checksums, verifier side (`odd/tasks/minisign.md` S5, S6). `qbit-vault update` downloads `checksums.txt.minisig` after the SHA-256 check and verifies it with the release public key compiled into the binary before it extracts anything; a missing, malformed or non-matching signature stops with `the release <version> is not signed with the QBit Vault release key; nothing was changed` (exit 1), leaves the installed binary byte-identical and never falls back to the SHA-256 alone. `update --check` is unchanged. `install.sh` and `install.ps1` pin the same key: when `minisign` is on `PATH` they verify `checksums.txt.minisig` before writing anything (a release at or above `v1.4.0`, the first signed one, without it is refused; an older explicit version says it is unsigned), and when it is not they print `minisign not found: checksums.txt was checked with SHA-256 only. Verify the signature with: minisign -V -P <key> -m checksums.txt -x checksums.txt.minisig`. A test keeps the key in the binary and in both installers equal to `defaults/release-key.pub`.
- Minisign-signed checksums, release side (`odd/tasks/minisign.md` S4, S8). GoReleaser now publishes the release as a draft; a new `sign` job (environment `release-signing`, `contents: write` only, the only job that sees `QBIT_VAULT_SIGNING_KEY`) downloads the draft's assets, checks them against `checksums.txt`, signs it with `tools/release-sign`, verifies the signature with the pinned key, uploads `checksums.txt.minisig` and publishes; the server image runs after it, and a failing step leaves the release a draft. The release job's tests run with `QBIT_VAULT_RELEASE_CHECK=1`, so a release cannot be built while the test key is pinned. `release-sign verify <file>` checks `<file>.minisig` against the pinned key. The release notes show the `minisign -V` command next to `gh attestation verify`. Docs: how to verify a release and the one-time owner setup (`docs/INSTALL.md`). The signature itself is the authenticity proof and is not attested.

## [1.3.0] - 2026-11-11

An output and write guard for every agent host: Claude Code, Codex and the Pi / Gentle Shell extension (qbit-vault-pi 0.2.1) redact built-in tool output and block file writes that carry a stored value, and withhold the output when it cannot be checked.

### Added

- Output and write guard (`odd/tasks/output-guard.md`). `qbit-vault hook pre-write` denies a file write or edit whose input carries the value of a stored `secret` entry in any encoding (`This edit would write the value of the stored secret NAME to a file, so qbit-vault blocked it. Give the value to the command that needs it with secret_exec instead.`, names only). `post-bash`, `post-read` and `pre-write` take `--host claude|codex|pi` (default `claude`) to pick the output protocol; `codex` answers `{"decision":"block","reason":…}` for a changed or withheld output and a `permissionDecision: deny` for a write. Claude Code: `init` and `sync` now also register `post-read` on `Grep` and `Glob` and `pre-write` on `Write`, `Edit`, `MultiEdit` and `NotebookEdit` (snapshot first, removed by `uninstall`, reported by `doctor`). Codex: `init` and `sync` register `PostToolUse` on `Bash` (`hook post-bash --host codex`) and `PreToolUse` on `apply_patch` (`hook pre-write --host codex`) in `~/.codex/hooks.json`, merged next to the hooks of other tools with a snapshot and an atomic write, removed by `uninstall` and reported by `doctor` (`host.codex.hooks`). Codex skips a new hook until the user trusts it in `/hooks`, so `init` and `sync` print a reminder; qbit-vault never writes Codex's trust state. A redacted Codex block reason above 8,000 bytes is cut after the redaction with the line `[output truncated by qbit-vault]`, never inside a `[REDACTED:NAME]` marker. Pi: the extension `qbit-vault-pi` 0.2.1 (version bump; install tag `pi-v0.2.1`, published by the maintainer) sends the results of the built-in `bash`, `powershell`, `read`, `grep`, `find` and `ls` tools to `post-bash|post-read --host pi` and replaces the text with the redacted or withheld answer (images stay, `structuredContent` is dropped), and sends `write` content and `edit` `newText`s to `pre-write --host pi`, blocking with its reason. No binary: everything passes. A timeout (30 s), a crash or an unreadable answer withholds the output with `output withheld: qbit-vault could not check it for secrets (timeout|internal error)` and blocks the edit with `qbit-vault could not check this edit for secrets (<reason>)`. The install line `init` and `sync` print now names `pi-v0.2.1`.

### Fixed

- Codex output guard follow-ups (`odd/tasks/output-guard.md` S10). The Codex hook command now works for any executable path: `command` quotes it for sh (single quotes, so spaces, `"`, `$`, backticks, `%`, `&`, parentheses and non-ASCII are carried) and the new `commandWindows`, Codex' Windows-only override, calls it from PowerShell (`& '<path>'`). Before, a path with a quote, `$`, a backtick or `%` got no guard at all. The only path refused is one hooks.json cannot hold (not valid UTF-8); `init` and `sync` then print `Codex output guard not installed: the qbit-vault path cannot be written into a hook command …` under `host codex: failed at hooks`, and `doctor` warns on `host.codex.executable`. Every Codex hook entry gains `commandWindows`, so `sync` rewrites them once and Codex asks to trust the changed hooks again. Which shell runs a local hook is not documented by Codex; the choice follows its docs and binary strings (`docs/AGENT_INTEGRATIONS.md` § Codex).
- `hook pre-write` scans only the text a call adds to a file and the name of the file it writes, so removing a stored value from a file is allowed: `Write.content`, `Edit.new_string`, `MultiEdit.edits[].new_string`, `NotebookEdit.new_source`, Pi `write.content` and `edit.edits[].newText`, and for Codex `apply_patch` only the `+` lines (`*** Add File` and the hunks of `*** Update File`), never context or `-` lines. An unknown tool or input shape is still scanned whole.
- `qbit-vault-pi` 0.2.1 (tag `pi-v0.2.1`) sends the written file's `path` to `pre-write` and checks a write even when its content is empty, so a file named by a stored value is blocked. 0.2.0 (tag `pi-v0.2.0`, published before this fix) sent only the content; use 0.2.1 with qbit-vault 1.3.0.
- `sync` prints the Codex trust reminder when it writes the Codex hooks (the line was only printed by `init`).

### Changed

- The post hooks no longer fail open. With no vault, or nothing to redact, output passes unchanged and nothing is printed, as before. When a vault exists but cannot be checked (a locked passphrase vault, an unreadable vault, a panic, an event over 64 MiB) `post-bash` and `post-read` replace the whole output with `output withheld: qbit-vault could not check it for secrets (<reason>)` (`vault locked`, `output too large` or `internal error`; fixed strings), keeping the shape of the tool result, and `pre-write` denies the edit. Before, a locked passphrase vault let the output through unredacted with a warning. The `user-prompt` hook keeps its old behavior. The agent skill describes both messages and what to do.

## [1.2.1] - 2026-11-11

A visible `text` entry no longer blocks a prompt, and grant notes ignore other sessions.

### Fixed

- The `user-prompt` hook no longer blocks a message that carries the value of a `kind: text` entry (a URL, a host, a region captured as a visible field). Such a value is stored so commands can use it, not because it is secret, and every message that mentioned it was blocked (`This message contains the value of the stored secret DOKPLOY_URL ...`). It is still stored, injected by `exec` and redacted by `post-bash` / `post-read`; a message that also carries a `secret` entry is still blocked and names only that entry, and a well-known secret shape still blocks.
- A `session` or `once` grant of another session no longer makes `secret_list` and the `grant_required` message say the grant is for an earlier value of the entry: it would not apply even for the current value, so they say nothing about it. `secret_list` now refuses, as `secret_exec` does, when the working directory cannot be resolved, instead of comparing grants against the unresolved path.

## [1.2.0] - 2026-11-11

The Pi / Gentle Shell extension, and a blocked message that says what matched and what to do (#45).

### Fixed

- A message blocked by the `user-prompt` hook now says what matched and what to do (#45). The reason names every stored secret whose value is in the message (name only, sorted, at most 5 then `and N more`; a `[REDACTED:X]` already in the text is not reported) or the kind of well-known shape (GitHub token, AWS access key, Slack token, JWT, ...), never the text, and ends with fixed advice: store it with `qbit-vault set NAME`, or, when a background job or another agent's report printed it, run the command through `secret_exec`. The block itself stays: the host cannot rewrite a prompt, and letting it through would hand the value to the model. The agent skill now tells the model to run background jobs, scripts and subagent commands that use a credential through `secret_exec`, so their output and completion notice are redacted.

### Added

- `packages/qbit-vault-pi`, the Pi / Gentle Shell extension (distributed as a git tag, not on npm): `/vault list|set|rm|revoke|audit|doctor` commands the user runs without the model, a vault status in the footer (`🔐 <n> grants`, `🔐 vault`, `🔒 locked`), paste interception that asks to store a secret-shaped message in the vault and sends `secret://NAME` instead (or nothing), and a revoke of the session's grants when Pi exits. It never opens the vault and never keeps a value: it runs the `qbit-vault` binary and passes values over stdin only. A new `pi-extension` CI job typechecks, builds and tests it, and a Go test keeps its `secret-patterns.yaml` equal to `defaults/secret-patterns.yaml`. Terminal capture, a bash override, read/write guards and a sidebar entry are not in v1 (`docs/GENTLE_SHELL_EXTENSION.md`).
- Pi extension distribution without npm: a manual workflow `pi-extension-release` builds and tests the package, assembles a tree with a `package.json` that has no `devDependencies` or `scripts` (`packages/qbit-vault-pi/scripts/assemble-dist.mjs`), `dist/`, `secret-patterns.yaml`, `README.md` and `LICENSE`, commits it (no parent the first time, then the previous `pi-extension` head, never forced) and pushes the immutable tag `pi-v<version>`; it refuses a tag that exists. Install with `gentle-shell -- install git:github.com/qbitdevz/qbit-vault@pi-v0.1.0` or `pi install git:github.com/qbitdevz/qbit-vault@pi-v0.1.0`. `init` and `sync` now print that command, for the Pi host only and as a suggestion, and never run it.

## [1.1.0] - 2026-11-10

Self-update, Windows dialogs from WSL, the passphrase asked on demand, a sturdier MCP server, and the fix for #42.

### Fixed

- `secret_list` showed a project grant that `secret_exec` then refused with `grant_required` (#42). The listing matched a grant by record only, while `exec` also requires a project grant of a global secret to be for the exact repository it was approved in, so a grant approved in one repository showed as active from another directory. The listing now uses the same check as `exec` (without spending a `once` grant) for the caller's repository root; a grant that exists but does not apply is `"grant":null` with a new optional `grant_note` (contract 1.0 stays valid: the field is additive), and the `grant_required` message says when the grant is for another directory or for an earlier value of the secret. The agent skill says what to do.
- A tool call that waits for a dialog is no longer lost when the client gives up. The MCP call's context now reaches the dialog: when the client cancels, the native helper is killed (or the terminal prompt stops) and nothing is stored, granted or audited as a capture or grant, even if the user answered at that instant; the call ends with a retryable `internal` refusal and starts no cooldown. While a call with a progress token waits, the server sends `notifications/progress` every 15 s so clients keep waiting.
- Two concurrent `secret_request` / `secret_manage` calls no longer open two dialogs at once: the server shows one at a time, and a waiting call that is cancelled never shows its dialog.
- The agent skill now says what to do for every refusal type (`rate_limited`, `invalid_name`, `no_project`, `not_model_callable`, `vault_corrupt`, `timeout`, `contract_mismatch`, `internal`); a test fails when a refusal type has no row. The `vault_locked` row no longer says the terminal is the only way to unlock.
- Under WSL the capture, permission and passphrase dialogs are the Windows ones (`powershell.exe` at its fixed `/mnt/c/Windows/…` path) instead of sending the user to a terminal: WSL is detected by `WSL_DISTRO_NAME` or the WSLInterop registration, the helper is chosen before `zenity` and `kdialog` whether or not `DISPLAY` is set, and `QBIT_VAULT_PROMPT` still forces a backend. `doctor` names the backend (`prompt: powershell (WSL)`); it says nothing when the backend is the terminal.

### Added

- An agent no longer sends you to a terminal to unlock the vault. In passphrase mode, when `secret_request` or `secret_manage` (and the host transport's `request`, `manage`, `grant`, `revoke`) find the vault locked, they ask the passphrase in a dialog headed `Vault passphrase` that names the requester and the secret (`Claude Code wants to use GITHUB_TOKEN. Unlock the vault to continue.`). A right passphrase unlocks with the same cache and time as `qbit-vault unlock`, then the call asks for its own permission as usual (unlocking never grants); a wrong one answers the retryable `vault_locked`; cancelling is `user_declined`; with no prompt backend nothing changes. The unlock is audited (`unlock`: requester and names, never the passphrase). `secret_exec` and `secret_list` still never open a dialog: their `vault_locked` message now tells the agent to call `secret_request`, and the skill says so. `QBIT_VAULT_NO_PROMPT_UNLOCK=1` turns the dialog off for agent calls; commands you run are not affected.
- `qbit-vault update` and `qbit-vault update --check`: bring the installed binary to the latest stable release. It confirms through the out-of-band prompt (user-only; `not_model_callable` without one), downloads the archive for your system and `checksums.txt` over HTTPS, verifies the SHA-256, and swaps the binary atomically (on Windows the running `.exe` is renamed to `.old-<id>` and cleaned on a later run). Any failure leaves the installed binary untouched. It then runs `sync` of the new binary when the vault is set up (`QBIT_VAULT_NO_SYNC=1` skips it). `--check` only reports; `--json` is supported for both. A build that is not a release refuses to update itself. The new binary is flushed to disk before the swap (and the directory after it on POSIX). The vault, grants, audit log and sync state are never opened or written. In the TUI, `c` (check now) keeps the last known result until the new one arrives, and a failed re-check keeps a known newer release.
- The TUI tells you about a new version: every time it opens it checks for a newer release in the background (5 s timeout; the first screen never waits, and no network only shows `could not check for updates` in the Update section). A newer release puts `update available <version>` in the header and the Update section shows the current and latest versions, the release notes link and `u update now`, which runs `qbit-vault update` with the TUI suspended for the confirmation. `QBIT_VAULT_NO_UPDATE_CHECK=1` turns the open-time check off (the section offers `c check now`); a build that is not a release makes no check and does not offer `u`. The TUI still holds no secret value and creates no grant.

## [1.0.0] - 2026-11-10

The first stable release. QBit Vault now lives at `github.com/qbitdevz/qbit-vault`. Everything below is on top of 0.1.0-beta.17.

### Fixed

- A device the account revoked can join again (`remote join`, pairing or `--recovery`): it takes a new device id and its project roots move to it, so project secrets still resolve; the old id stays revoked. A refused join changes nothing.
- The joiner's confirmation code is asked as its own question, headed `Confirmation code`, without the `Saved in` / `Value` lines of a secret request.
- `remote devices` shows `last seen` from the server and `last sync` only when known, instead of `last sync: never` for a device that only pulls (`--json` adds `last_seen`).
- A new passphrase that does not match its confirmation (vault, export) is asked again, up to 3 times, before it fails with `passphrases do not match`.
- `request` names the field that was stored meanwhile when several are asked.
- `restore` reports an unreadable `keys/retired.enc` instead of "backup cannot be opened"; vault temp files are created with `O_EXCL`; promoting a staged key (`rekey`) and `key.enc` writes retry the transient sharing errors of Windows; `init --passphrase` stops when the OS keychain cannot be read instead of assuming it holds no key.
- Windows: `doctor` and `perm.Check` no longer call a file with an empty ACL (nobody can open it) or an unrelated owner private, and `EnsureFile` repairs the ACL.
- A stale lock is broken under a `.break` guard that re-checks its age, so two processes cannot delete a lock another one just took.
- `audit --verify` and `doctor` report a missing `audit.head` next to two or more audit records as `head_mismatch` (it was valid, so deleting the head hid a truncation); a log of one record without a head is still fine.
- A declined or cancelled `request` also blocks the same name and layer for every session for 30 s, so a new session cannot re-prompt it at once.
- `request` no longer overwrites a value that `set` stored while the prompt was open: it answers `internal` (retryable) `<NAME> changed while it was being asked; ask again` and stores nothing.
- `import` refuses names that change how a child starts (`LD_PRELOAD`, `PATH`, …), with the same message as `set` and `exec`.
- The dump guard inspects the script of `pwsh -c`, `-co`, `-com`, … (any prefix of `-Command`).

### Changed

- Documented limit: `keys/retired.enc` has no rollback counter in `state.json` (THREAT_MODEL R8, STORAGE § Retired keys).
- The project moved to `github.com/qbitdevz/qbit-vault` (the Go module path, the installers, the release links and the server image `ghcr.io/qbitdevz/qbit-vault-server` follow). Old links redirect; images up to 0.1.0-beta.17 stay at `ghcr.io/qubiit0/qbit-vault-server`.
- The README is rewritten for the first stable release, with a terminal GIF, a TUI screenshot and a TUI tour (`assets/demo/`, recorded from the real binary on a throwaway demo vault; `bash assets/demo/make.sh` regenerates them). Every document was checked against the binary's `--help` and behavior: text that called finished things planned, pending or unpublished (the server image, the installers, build provenance) is gone, and what is still not built (npm package, Homebrew formula, Pi extension, Minisign signatures, `qbit-vault update`) is stated plainly in `docs/ROADMAP.md`.

## [0.1.0-beta.17] - 2026-11-07

This release also carries the build provenance attestation and the `ghcr.io/qubiit0/qbit-vault-server` image that 0.1.0-beta.16 lacks: its attestation step failed on a transient error of the Sigstore transparency log after the release was published, so its server-image job did not run. The beta.16 binaries and checksums are unaffected.

### Fixed

- Dump guard and pre-bash hook: `pwsh -EncodedCommand` is refused after any valued option (`-WorkingDirectory /f`, `-ep:Bypass`, quoted values), as `-e:VALUE`, and with typographic dashes; `bash --rcfile FILE -c …` no longer hides its script. The hook's command scanner keeps non-ASCII bytes intact.
- The dump guard's compiled-pattern cache is capped (64 name sets).
- `remote rekey` and `remote revoke-device` print the unknown-device notice and audit the revocations as soon as the server accepted the rotation, so a later local failure cannot skip them.
- `install.sh` picks the newest release from minified (one-line) JSON too.
- The dialog that shows the confirmation code on the approving device is headed `Confirmation code`, not `Pairing code`.

### Security

- Docs: the pre-bash hook is best effort (the boundary is the prompt plus redaction), the POSIX tree kill reaches the process group only, and a project is identified by its path (`THREAT_MODEL.md` R17-R19, `STORAGE.md`).
- `exec` refuses to inject a secret under an environment name that changes how the child starts (`LD_PRELOAD`, `LD_LIBRARY_PATH`, `LD_AUDIT`, `DYLD_*`, `BASH_ENV`, `ENV`, `PATH`, `PATHEXT`, `PYTHONSTARTUP`, `NODE_OPTIONS`, `PERL5OPT`, `RUBYOPT`, `COMSPEC`, `PROMPT_COMMAND`); `set` refuses such a name. Usage error naming the variable, never a value.

## [0.1.0-beta.16] - 2026-11-07

### Fixed

- A device that joins by pairing starts with the version floor of the device that approved it (`last_version` inside the key envelope), so a server that serves it an older version on its first round is refused as `remote_rollback`. An envelope from an older approver still joins. A device running 0.1.0-beta.15 or older cannot join through an approver on this version (it stops with `the pairing could not be confirmed` and nothing is kept): install the latest version on the new device first.
- `remote rekey` and `remote revoke-device` no longer fail when the server lists a device the roster does not know (left by an interrupted approve): it is revoked in the same call (`unknown device <id> was revoked`).
- Conflicts dropped for age (30 days) or count (100) are no longer silent: the round audits `<n> old conflict(s) discarded` and `remote sync` says so on stderr.

### Changed

- Known limitation, documented: a revoked device cannot rejoin with its id. Export what only it holds (`qbit-vault export FILE`), then join from a fresh vault home as a new device (REMOTE_SYNC § 4.5).

## [0.1.0-beta.15] - 2026-11-07

### Fixed

- Sync URLs are compared as origins: case, a default port (`:443`/`:80`), a path or a trailing slash no longer make a login fail. When a login is still refused because the server is configured for another URL, the message names both (`the server is configured as <origin>; you used <url>. Use the same URL ...`). `/v1/info` gains an optional `origin` field.
- `remote register`: the check of the recovery key's last four characters no longer ends after 5 wrong answers; it repeats until it is right or you cancel, and a cancel says `run 'qbit-vault remote recovery-key --rotate' to get a new recovery key`.
- Server: creating a pairing for a code that is already pending is refused (409) instead of overwriting it; a refused `POST /v1/rekey` leaves no stored version; `POST /v1/auth/token` validates the device id like `challenge`.
- A recovery key whose body starts with `QVR1` is recognized with and without the `QVR1-` prefix.

### Changed

- `remote approve` asks two things, the pairing code and the device name. The name dialog is the consent (it says the device will be able to read every secret; Cancel refuses) and Enter takes `device <n>`.

## [0.1.0-beta.14] - 2026-11-07

### Added

- The release publishes the sync server image `ghcr.io/qubiit0/qbit-vault-server` (linux/amd64 and linux/arm64, tagged with the release version and `latest`, version baked in). `deploy/compose.image.yaml` runs it with the same hardening as `deploy/compose.yaml`: copy one file, set `QBV_SERVER_PUBLIC_URL`, `docker compose up -d`. `deploy/README.md` and `docs/INSTALL.md` show that path first.
- The server answers `GET /` with a small status page with the QBit Vault branding, its version and API version (no account or device information, no script, no external request, strict security headers). Secrets are still never managed on the web.
- README "First 5 minutes" with a screenshot of the real permission dialog (`assets/screenshots/permission-dialog.png`) and one line on `Once` versus `Always: in this project`.

## [0.1.0-beta.13] - 2026-11-07

### Changed

- The one-line installers are release assets: every release carries `install.sh` and `install.ps1` (listed in `checksums.txt`), releases are regular releases, and the README and docs use `https://github.com/QuBiit0/qbit-vault/releases/latest/download/install.sh` / `install.ps1`. The copies in `scripts/` stay. The release notes link that version's `CHANGELOG.md` section instead of listing commits.
- The installers end with one next step, `next: run 'qbit-vault init'`, and `init` ends with `Restart your coding agents so they load QBit Vault.` when it registered or changed an agent.
- `qbit-vault sync` ends with `(to sync secrets between devices: qbit-vault remote sync)` when the vault syncs with a server; the README and `docs/CLI.md` explain the two `sync` commands.
- Every GitHub Action in CI and the release workflow is pinned to a full commit SHA, and Dependabot updates them weekly.
- Clearer errors: an existing master key and failed host registrations point to `qbit-vault doctor`, and a mistyped flag adds `see 'qbit-vault <command> --help'`. The TUI Update screen says `Re-run the install command to upgrade`.
- Docs: where the installers put the binary and how to remove the Windows `PATH` entry, a copy-pasteable `set` / `grant` / `exec` example, what to do when the sync server is lost or wiped, and a bold line saying sync is optional.
- Dialogs speak with one voice on Windows, macOS, Linux and the terminal. Every window is titled `QBit Vault` and its heading says what it is (`Secret request`, `Permission request`, `Confirm`, `Recovery key`, `Pairing code`, `Vault passphrase`, `Export passphrase`); the `qbit-vault:` title prefix is gone.
- The permission question names who asks and puts the reason on its own line: `Claude Code wants to use GITHUB_TOKEN (all projects).` / `Why: <reason>`. Replacing a value at an agent's request offers `Replace, allow once`, `Replace, always in this project`, `Replace, but ask me before each use` and `Don't replace`.
- Passphrase prompts say what they protect: `Vault passphrase`, `Export passphrase (protects this backup file)` (asked again as `Type the export passphrase again`) and `Passphrase of the export file`. `Who:` reads `you (qbit-vault)` for a command you run.
- Buttons say the action (`Save`, `Continue`, `Done`; `Confirm` / `Decline` is unchanged), the Windows confirmation highlights `Decline`, and the request lines are a two-column grid. The several-fields form has no `Value:` line; each box says whether it is hidden.
- Shorter, consistent copy: `Paste or type the value. The agent never sees it:`, `Value (hidden): `, `Type a number from 1 to N, or press Enter for the default.`, `No answer in time; nothing was saved.`, `Save it, don't allow yet`, a plainer quotes check, and `all projects` / `Only this project (<label>)` for layers everywhere. The TUI says `asked in a secure prompt` and `hidden`.

### Fixed

- `install.ps1` compares `PATH` entries ignoring a trailing `\` (no duplicate entry on a re-run) and turns a GitHub API failure into `could not reach the GitHub API (rate limit or network); set QBIT_VAULT_VERSION=vX.Y.Z and try again`.
- Ctrl-C at a terminal menu, y/N question or Press-Enter screen cancels (exit 1) instead of killing the process mid-write.
- Linux with only kdialog shows the recovery key and the pairing code in the terminal instead of failing; zenity dialogs are 480 px wide and their lists have no `Pick` / `Index` headers; the macOS icon is `note`, and `caution` only for a removal.

## [0.1.0-beta.12] - 2026-11-06

### Fixed

- Dump guard: it reads the script of a shell called with options before `-c` (`bash -o pipefail -c 'printenv'`, `sh --login -c …`, `bash -O extglob -c env`), which it used to let through.
- `pwsh`/`powershell` with an encoded command (`-e`, `-ec`, `-enc`, `-EncodedCommand`) is refused as `dump_command` while a secret is injected, and by the pre-bash hook.
- Redaction also matches the value in UTF-16LE and UTF-16BE (Windows PowerShell 5.1 `Out-File`), in command output and in files read by the post-read hook.
- `prompt --value` for a name that already exists issues a token bound to that record, so it cannot be redeemed against a record that replaced it.
- A panic in an MCP tool handler or a broker op answers the typed `internal` refusal and the server keeps serving; no panic text or stack is printed.
- The backup of the previous vault files is written with `fsync` like the live files.
- Linux: the unlock cache is used only when `XDG_RUNTIME_DIR` is on tmpfs; otherwise the passphrase is asked each time and nothing is written.
- A lock file stamped more than the stale age in the future (clock skew, a copied home) is treated as stale instead of "vault is busy" forever.

## [0.1.0-beta.11] - 2026-11-06

### Fixed

- Server hardening (`qbit-vault-server`; the client is unchanged):
  - `QBV_SERVER_TRUST_PROXY` is now the number of trusted proxies, and the client IP for rate limits is the Nth `X-Forwarded-For` entry from the right (it was the leftmost, which anyone could forge). `1` keeps its meaning of one proxy; use `2` behind Cloudflare and Traefik. Unset or `0` ignores the header; any other value exits 2.
  - Request bodies are capped at 64 KiB on every route except `PUT /v1/vault`, `POST /v1/rekey` and `POST /v1/accounts` (9 MiB): 413 `too_large`, nothing stored.
  - `QBV_SERVER_BOOTSTRAP_INVITE` must have at least 12 different characters (and 24 in total); a restart no longer extends its 24 h expiry; account creation is limited to 10 per hour per IP.
  - An invite is claimed atomically: two simultaneous account creations with one invite make one account.
  - Expired nonces, tokens and pairings (including their files) are swept; at most 1000 pairings are pending at once (then 429); the rate limiter evicts only expired entries instead of resetting every counter.
- Windows: the recovery key and pairing code dialogs always show the whole code (it sits alone in the selectable box, sized to its content; the explanation is above it).
- Linux: pressing Enter on a yes/no confirmation now declines, as on macOS and Windows (zenity `--default-cancel`; kdialog shows the confirmation as a list with Decline preselected, so Enter, Escape and closing the window all decline).
- `init` and `sync` no longer print an install command for the Pi extension (it is not published yet), and `--json` no longer has `install_command`.
- `SECURITY.md`: the latest release is the supported version.
- Sync client: it never follows a redirect (a 3xx answer is `remote_unreachable`), so sealed data only goes to the configured server.
- `remote approve`: once the server accepted the approval, the confirmation code is shown first; a later roster or sync failure is a warning, not an error.
- Installers: without `QBIT_VAULT_VERSION` they installed the first release the GitHub API lists, which orders by tag text, so `v0.1.0-beta.10` lost to `v0.1.0-beta.9`. They now take the release with the latest publish date. The installers are served from `main`, so the fix applies as soon as it merges.

## [0.1.0-beta.10] - 2026-11-06

### Fixed

- `export`: a vault whose only secrets are project layers not linked on this device says so instead of "the vault is empty"; an export too large to import back (over 64 MiB) is refused instead of written; `import --from-export` refuses a header asking Argon2id for more than 512 MiB (was 1 GiB).

## [0.1.0-beta.9] - 2026-11-06

### Added

- `qbit-vault export FILE`: an encrypted, portable backup of the whole vault (every layer and secret with its metadata, no grants or keys) sealed under a passphrase you choose at export time (at least 12 characters; Argon2id 128 MiB, XChaCha20-Poly1305). It needs no server, no sync and no account. `qbit-vault import --from-export FILE` restores it on any machine, including an empty vault just created by `init`: secrets return to their own layer, those with a name that already exists are replaced after a question (`--yes` skips it), every other secret and grant is untouched.
- Audit event `export` (a count only).

## [0.1.0-beta.8] - 2026-11-06

### Changed

- Windows dialogs follow the QBit Vault look (dark background, clear heading, Segoe UI, primary button on the right), and a recovery key or pairing code sits in a read-only box you can select and copy instead of typing it by hand.
- Permission questions from an agent offer three answers: `Once: only the next command` (preselected), `Always: in this project, until you revoke it` (inside a repository) and `Don't allow`. The session answer is gone (a restarted agent is a new session, so it kept asking), and so is the 12-hour answer of 0.1.0-beta.7. A global secret approved "always" is approved for that repository; another repository asks once. Outside a repository only once or no. `grant --scope session`, `set --grant session` and the `prompt` command's `--scopes` are unchanged.

## [0.1.0-beta.7] - 2026-11-06

### Changed

- Permission dialogs inside a repository: the session answer becomes `12 hours: in this project, even if the agent restarts`. A session ended whenever the agent restarted (a restarted MCP server is a new session), so the same question came back; the new answer is a project grant that ends after 12 h. Outside a repository the session answer stays. The `prompt` command and `set --grant` are unchanged.

### Added

- `qbit-vault-server`: `QBV_SERVER_BOOTSTRAP_INVITE` gives a server with no account its first invite through the environment, for hosted platforms where `invite` cannot be run inside the shell-less container. Hash only, single use, 24 h, never logged, ignored once an account exists.

## [0.1.0-beta.6] - 2026-11-06

### Added

- A global secret can be granted `Project: always in this project, until you revoke it`: the permission is bound to the repository it was approved in, survives agent restarts and new conversations there, and never reaches another repository (a nested one included). Before, global secrets offered only `once` and `session`, so a restarted agent asked again.

### Changed

- The session choice reads `Session: until the agent restarts (max 12h)`, which is what it does: a restarted agent is a new session.

## [0.1.0-beta.5] - 2026-11-06

### Added

- Before saving a typed value, qbit-vault points out pasted surrounding quotes or invisible characters (zero-width spaces, BOM, no-break space) and offers to drop them, the usual reason a service rejects a token that looks right. A clean value asks nothing more.

### Changed

- The capture and permission dialogs use plain words: who asks (the agent's name and a short session id), the secret, why, where it is saved, and that the value stays hidden from the agent. Permission choices read `Once: only the next command`, `Session: this agent session, for 12h`, `Project: always in this project, until you revoke it` and `Don't allow`.
- The agent skill says what to do when a service rejects a credential: check presence with `${#NAME}` only, tell the user what the service expects, propose one replace, and stop if that fails too.
- Replacing a value at the agent's request (`secret_manage replace`) is one decision that also sets its permission (`Replace, then Session: ...`), so the agent's next command needs no second permission dialog.

## [0.1.0-beta.4] - 2026-11-06

### Changed

- `init` on a machine without an OS keychain (WSL, a headless Linux box) asks for a passphrase instead of failing with `vault is locked`, and says why; with no terminal to ask it names `--passphrase --passphrase-stdin`.

### Fixed

- `prompt --value` refuses a terminal on file descriptor 3 (the value would show on screen); `/dev/null` still works. On Linux the Go runtime's epoll descriptor is recognized by asking the kernel.

## [0.1.0-beta.3] - 2026-11-05

### Added

- The `qbit-vault` agent skill: `init` and `sync` install it for Claude Code (`~/.claude/skills`) and, as one shared file, for Codex and Pi (`~/.agents/skills`); it is rewritten only when a release changes it, `doctor` reports a stale copy, and `uninstall` removes it. A user's own `SKILL.md` at that path wins: it is never replaced, checked or removed.

### Fixed

- Registering a host whose config already held the qbit-vault entry (for example after `state.json` was lost) no longer fails with `vault: invalid host record`.

## [0.1.0-beta.2] - 2026-11-05

First public release. The `v0.1.0-beta.1` tag exists but its release job failed before publishing anything; it is kept, not moved (published versions are never overridden).

### Added

- One-line install: `scripts/install.sh` (Linux, macOS) and `scripts/install.ps1` (Windows) download a release archive and verify its SHA-256 before installing. Re-running them upgrades an existing install in place (also a `go install` copy), atomically and with agents running, and runs `qbit-vault sync` when the vault is already set up; GoReleaser release archives for linux, darwin and windows on amd64 and arm64 with `checksums.txt` and GitHub build provenance.
- `qbit-vault version` reports the module version of a `go install` build and the commit of a checkout build.
- Encrypted local vault (XChaCha20-Poly1305) with the master key in the OS keychain or behind a passphrase; global and per-project layers; snapshots and restore.
- Grants (once, session with a 12-hour default, project), approved only by the user in a native dialog or the terminal; revocation.
- Per-command injection with streaming redaction of every active value and its common encodings, and a guard against commands that would print a value.
- Hash-chained audit log with verification.
- MCP server with four tools for coding agents: `secret_list`, `secret_request`, `secret_exec`, `secret_manage`.
- Host registration for Claude Code (MCP, hooks, deny rules), Codex and Gentle Shell/Pi (MCP), with config snapshots and byte-exact uninstall.
- Zero-knowledge self-hosted sync with `qbit-vault-server` (Docker image): device pairing, three-way merge, conflicts, history and restore, account rekey and device revocation.
- Interactive TUI (`qbit-vault tui`, or `qbit-vault` with no arguments in a terminal): first-run wizard and a three-pane home for secrets, grants, hosts, audit, sync and doctor. It never holds a secret value.
- `doctor` health report.

### Changed

- The broker contract is `qbit-vault.secrets-broker/v1` (was `gentle-ai.secrets-broker/v1` before any release).

### Fixed

- Redaction now also catches the Go 1.26 JSON encoding of a value that contains invalid UTF-8.
