# Storage, cryptography, keychain, grants and audit

## Vault file: `vault.enc`

A JSON envelope with a cleartext header and one AEAD-encrypted body. The header is authenticated as additional data, so it cannot be altered without detection.

```json
{
  "format": "qbit-vault/1",
  "cipher": "xchacha20poly1305",
  "nonce": "<24 bytes, base64>",
  "aad": { "format": "qbit-vault/1", "cipher": "xchacha20poly1305", "created_at": "…", "writes": 42 },
  "ct": "<ciphertext+tag, base64>"
}
```

- There is no `kdf` field: the body is always encrypted with the 32-byte master key, and `key.enc` (§ Master key) is the only place that describes how a key was wrapped. The top-level `format` and `cipher` repeat the values inside `aad`, which is the authenticated copy: the two must match, any other mismatch, an edited header field or an unknown top-level field is `vault_corrupt`.
- A fresh 24-byte nonce is generated for every write. XChaCha20's 192-bit nonce makes random nonces safe without a counter.
- `aad.writes` is a monotonically increasing counter, also stored in `state.json`; a vault file with a lower counter than `state.json` is treated as a rollback and `vault_corrupt` is raised until the user runs `restore`.

### Plaintext body

```json
{
  "schema": 2,
  "global": {
    "GITHUB_TOKEN": {
      "id": "9f2c…",
      "value": "…",
      "kind": "secret",
      "description": "GitHub PAT, repo scope",
      "sensitive": false,
      "binaries": ["gh", "git"],
      "hosts": ["api.github.com"],
      "created_at": "…", "updated_at": "…",
      "hlc": "1793782800123.0@3fa1…"
    },
    "DATABASE_URL": { "value": "…", "description": "local dev db", "…": "…" }
  },
  "projects": {
    "7c41…": {
      "label": "shop-api",
      "origin": "github.com/acme/shop-api",
      "roots": { "3fa1…": "/home/me/shop-api", "b20e…": "C:/Users/me/code/shop-api" },
      "hlc": "…",
      "secrets": {
        "DATABASE_URL": { "value": "…", "description": "shop-api staging", "…": "…" },
        "DB_HOST": { "value": "…", "kind": "text", "…": "…" },
        "STRIPE_SECRET_KEY": { "value": "…", "sensitive": true, "…": "…" }
      }
    }
  },
  "tombstones": [ { "key": "global/OLD_TOKEN", "hlc": "…", "deleted_by": "3fa1…" } ],
  "conflicts": [],
  "devices": {
    "3fa1…": { "label": "laptop", "sign_pub": "…", "box_pub": "…", "added_at": "…", "added_by": "register",
                "revoked_at": null, "last_sync": { "version": 41, "at": "…" } }
  }
}
```

**Schema 2.** `schema` is absent in schema 1 bodies (the format before sync). Schema 2 adds, per record, `kind` (`secret` or `text`, default `secret`; R-VAULT-06) and `hlc` (the hybrid logical clock of its last change, `REMOTE_SYNC.md` § 7.3); keys `projects` by a random 16-byte hex **project id** with `label`, an optional normalized `origin` URL read from `.git/config` when the layer is created, and `roots` (device id → canonical root); and adds `tombstones`, `conflicts` and `devices` (the roster, empty until sync is enabled). A vault without sync uses the same schema; its `roots` hold only its own device. **Migration** happens on the first save after an upgrade, under the vault lock and with the usual snapshot: every schema-1 project layer gets a new id, `roots: {<this device>: <old key>}` and `origin` when the root still has one; every record gets `kind: "secret"` and an `hlc` from the current time; `schema` becomes 2. A schema-1 binary refuses a schema-2 body as `vault_corrupt` with the message `vault was written by a newer qbit-vault; upgrade`, and a body with a `schema` higher than it knows is refused the same way.

**Previous value (issue #62).** A record that had its value replaced (`set` over an existing name, `secret_manage replace`, an import over an existing name, a `revert`) carries one more field inside the same encrypted body: `"previous": {"value": "…", "replaced_at": "<RFC 3339>"}`: the value it replaced and when. One level only: a second replace discards the older one, `rm` removes it with the record, a metadata edit (`edit`, `mv`, `relink`) keeps it, and a replace with the value the record already has (the user accepted the same-value warning) keeps the previous value it had instead of pushing it out with a copy of the current one. It is **recoverable for 7 days** from `replaced_at` (`vault.PreviousRetention`, one constant). After that every reader treats it as absent (the record shows no `previous_until`, `revert` refuses, the redaction guards ignore it) and it is dropped while the body is loaded, so the next write of any kind does not write it; it is never restored after expiry. A `replaced_at` more than a day in the future (another device's clock) is not trusted and the value is dropped the same way. The drop is not a change of the record, so it gets no new `hlc` and two devices that each drop it do not conflict. It lives only in this body: it is not in `grants.enc`, `state.json`, the audit log, a log line or a side file, and it travels with the body: backups (every snapshot is the encrypted body), `restore`, `rekey` (re-sealed with the record), sync (§ below) and the schema-2 remote versions. It is **not** in the export file: an export record has a fixed set of fields that an older `import --from-export` refuses to see exceeded, so the export stays as it was and a restored record starts without a previous value. A `revert` (`qbit-vault revert`, or an agent's proposal the user confirms) swaps the two values, gives the record a new id and drops its grants exactly like a replace, and restarts the 7 days for the value it set aside, so a revert can be undone. Compatibility: the field is additive and the body `schema` stays 2. An older binary (v1.4.1 and before) opens the vault, backups and synced versions, ignores the field and drops the previous value of every record of the vault on any save, because it rewrites the whole body; it can neither show nor revert it. Backups made before a `rm` or an expiry still hold what they held, like any other value in a backup.

**Stamping.** No command writes an `hlc` or a tombstone itself: every save compares the body with the one it loaded, and a record (or project label/origin) that is new, changed or still without an `hlc` gets `<unix_ms>.<counter>@<device_id>`, never lower than the highest one in the body; a record that disappeared leaves `{key, hlc, deleted_by}` with the key `global/<NAME>` or `project/<id>/<NAME>`, removed again when the key comes back and purged after 180 days. A project layer whose root for this device is taken by another layer, or missing, is kept aside as unlinked and written back unchanged.

**Device id.** `state.json.device_id` is 16 random bytes (hex) created by `init` or by the migration. A vault from before device ids gets one on its first load (saved with the counter repair). It names this machine in `roots` and the roster whether or not sync is enabled.

**Record id.** Every record carries a random `id` (16 bytes from `crypto/rand`, hex) inside the encrypted body. It is created when the record is created and **regenerated whenever its value is replaced**; metadata edits (`edit`), `mv` and `relink` keep it (they keep the value). Grants bind to it (see § Grants). The id is internal: no command prints it.

### Layers

- `global` holds secrets usable from any directory. `projects` maps a canonical repository root to that project's own secrets. `label` is the root's base name, shown in prompts and `list`.
- **Resolution** of `NAME` for a `cwd`: find the repository root of `cwd` (`git rev-parse --show-toplevel`, else the nearest ancestor containing `.git`); find the project whose `roots[<this device>]` equals that root; if its `secrets[NAME]` exists use it, else `global[NAME]`, else `unknown_secret`. A project layer with no root for this device (it came from another machine through sync) is invisible until the user runs `qbit-vault link` (`REMOTE_SYNC.md` § 7.5). A project secret therefore overrides a global one with the same name only inside that repository (PRD R-LAYER-02).
- **Project root rule (v1):** the root is the nearest ancestor of `cwd` that contains a `.git` entry, either a directory or the file of a linked worktree. qbit-vault never spawns `git`. For a normal checkout this equals `git rev-parse --show-toplevel`. For a linked worktree whose link is confirmed in both directions (below) the root is its **main working tree**; any other `.git` file makes its own directory the root. Outside such an ancestor there is no project and only the global layer applies.
- Project roots are canonicalized (absolute, symlinks resolved, case-folded on Windows and macOS) before lookup. **Linked worktrees (issue #64).** A linked Git worktree shares the project of its main clone: the same project layer and the same `project` grants, from the worktree root or any directory under it. The vault follows the link only when the files Git writes confirm it both ways, read without running `git`: the worktree's `.git` is a regular one-line file `gitdir: <D>` (absolute, or relative to the worktree; Windows paths included); `<D>` is `<main>/.git/worktrees/<id>` with `<main>/.git` a real directory (a bare repository, or anything under `.git/modules`, which is a submodule, is never followed); its `commondir` file, when there, names the same `<main>/.git`; and its `gitdir` file names this worktree's `.git` file back (absolute, or relative to `<D>`), compared as symlink-resolved paths, case-folded only on Windows and macOS. A `.git` file that names a repository which does not point back (a planted file), a back-pointer that is missing, unreadable or over 4 KiB, a path that does not resolve, or a worktree moved since (its back-pointer is stale until `git worktree repair`) is not followed: that directory is its own project, as before. A project layer stored from inside a worktree before this rule is keyed by the worktree's path and is no longer found from there; `qbit-vault relink <worktree> <main>` moves it when the main clone has no layer yet.
- **Pause rule (R-LAYER-06).** A project layer remembers the origin remote its repository had when the layer was created (`origin`, normalized). When the repository at its root now has a different origin, or none, the layer is **paused** on this device: its names do not resolve (`ErrPaused`, and they never fall back to the global value, which would silently swap a project value for a global one), nothing is written into it or moved out of it (put, replace, edit, revert, import, `mv`), `list` marks it, and the project grants of global records bound to that root do not apply. Removing from it (`rm`) stays allowed because it narrows access. A layer without a stored origin is never paused: there is nothing to compare. `qbit-vault accept-origin` (user-only, confirmed out of band) stores the repository's current origin and drops the grants of the layer; the origin is part of the synced body, so accepting it on one device can pause the layer on another device whose checkout keeps the old remote.
- **A project is identified by its path.** The layer, and every `project` grant, belong to the canonical root, not to the repository's contents or remote. Another repository cloned at the same path later (after the first was deleted or moved) resolves to the same layer and inherits its secrets and grants; `rm` the secrets or `revoke` the grants first, or `relink` it elsewhere (`THREAT_MODEL.md` R18).
- Both layers live in this one encrypted body. Project paths, names and descriptions are as protected as the values. Nothing is ever written inside the repository.

The body is only ever materialized inside `internal/vault` for the duration of one operation, then zeroed (`crypto/subtle`-style wipe of the byte slices; Go cannot guarantee it against GC copies, which is accepted).

## Master key

- 32 bytes from `crypto/rand`.
- **Keychain mode** (default): stored via `go-keyring` under service `qbit-vault`, account `master:<vault-id>`, where `vault-id` is a random UUID written to `state.json`, so multiple vault homes on one machine do not collide.
  - macOS: login Keychain item; user may be asked to allow `qbit-vault` on first access.
  - Windows: Credential Manager generic credential; DPAPI-protected to the user.
  - Linux: Secret Service (GNOME Keyring, KWallet via bridge). If D-Bus/Secret Service is not reachable, fall back to passphrase mode and say so in `doctor`.
- **Passphrase mode**: `key.enc` = `{ format, kdf, nonce, ct }` with `format` = `qbit-vault-key/1` and `kdf` = `{ alg: "argon2id", salt: <16 B, base64>, t: 3, m_kib: 65536, p: 4 }`. `ct` = XChaCha20-Poly1305(derived_key, master_key) with a 24-byte random nonce. `derived_key` = Argon2id(passphrase, salt, t=3, m=64 MiB, p=4, 32 bytes). The AAD is the canonical JSON of `{ format, kdf }`, so the KDF parameters and salt are authenticated: altering them makes decryption fail. Before running Argon2, parameters outside `t` 1..10, `m_kib` 65536..1048576, `p` 1..16, or a salt that is not 16 bytes, are refused as corrupt, so a doctored file cannot make the process allocate gigabytes. A wrong passphrase and a tampered file are indistinguishable by design (`ErrBadPassphrase`, fixed message, never echoing input). A blank or whitespace-only passphrase is refused. `key.enc` is written atomically (temp file, `fsync`, rename; 0600 on POSIX).
- **Mode is implied by the files**: `key.enc` present means passphrase mode; otherwise the OS keychain. There is no mode field in `state.json`.
- **Unlock cache**: the unlocked key is cached only in a memory-backed runtime directory: `$XDG_RUNTIME_DIR/qbit-vault/<vault-id>.key` (0600 file in a 0700 directory, tmpfs on Linux), content `{ expires_at, key }`, for a fixed 8 h (`keychain.DefaultCacheTTL`; no `config.yaml` loader exists, so it is not configurable yet). It is used only on Linux, and only when `$XDG_RUNTIME_DIR` is set to an absolute path naming an existing directory on tmpfs or ramfs (checked with statfs; on a disk-backed path there is no cache, the passphrase is asked each time and nothing is written); the directory and file are made owner-only through `internal/perm`. Everywhere else (Windows, macOS, Linux without a memory-backed `XDG_RUNTIME_DIR`) there is no cache and the passphrase is asked on every unlock: those platforms ship an OS keychain, so passphrase mode is rare there, and a disk-backed cache would put the key on disk unencrypted. An expired entry is deleted and ignored; `qbit-vault lock` deletes the file.
- **Passphrase prompt**: `init --passphrase` (without `--passphrase-stdin`) asks the passphrase twice and every command that needs the key in passphrase mode with no cache entry asks it once, both through the prompt backend (the controlling terminal, echo off, never stdin, or a native dialog). The unlock prompt is used only when the prompt backend can ask; otherwise the vault stays locked (`vault_locked`) as before. An agent call (MCP, host transport) asks through the same backend with a dialog that names the requester and the secret, and a right passphrase is cached exactly as `unlock` caches it (same directory rule, same 8 h); it is audited as an `unlock` event. Ctrl-C or end of input is `cancelled` (exit 1) and a wrong passphrase is `vault_locked`; a successful unlock refreshes the cache where one is available.
- `qbit-vault rekey` rotates the master key: decrypt, generate new key, encrypt, swap, and update keychain/key.enc atomically with a backup of the old envelope, and add the old key to `keys/retired.enc` (§ Retired keys). There is no moment in which a crash leaves the vault sealed with a key that is not stored: (1) **stage** the new key durably (keychain account `master:next:<vault-id>`, or `key.next.enc` wrapped with the same passphrase, which is asked and must unwrap `key.enc` to the current key); (2) **re-seal**, under the vault lock and resumable: `vault.enc` (as a normal save, so the old envelope becomes a snapshot), then `grants.enc`, then `keys/retired.enc`, each opened with the new key first and the old one only when that fails; (3) **promote**: the staged key overwrites the main entry (`key.next.enc` is renamed over `key.enc`), the unlock cache is refreshed, the staged entry is deleted. A rekey refused before step 2 changed anything (a rolled-back vault) deletes the staged key. When the main key cannot open the vault and a staged key exists, the next command finishes steps 2 and 3 and warns `an interrupted rekey was finished`. A staged key left by a crash **before** step 2 protects nothing and is overwritten by the next rekey. With sync enabled it is the rekey of `REMOTE_SYNC.md` § 4.5: other devices receive the new key through the server, sealed to their device keys.

## Atomic writes and backups

Every mutation of `vault.enc`, `grants.enc`, `state.json` runs under the vault lock (below), then:

1. Copy current file to `backups/<UTC timestamp>/<filename>`, where the directory name is the UTC time formatted with the Go layout `20060102T150405.000000000Z` (for example `20261103T141500.123456789Z`; fixed width, so names sort chronologically) (the vault copy is already encrypted; no extra handling). Each snapshot file is written with `fsync` like the live files, so a power loss cannot leave a torn restore point. If that directory already exists (two saves on the same clock tick, which coarse Windows clocks allow), a fixed-width `-001`, `-002`, … suffix is appended, so snapshots never share a directory.
2. Remove leftover `<filename>.tmp.*` files from a crashed save (safe: the lock is held), then write new content to `<filename>.tmp.<pid>.<8 random hex>` in the same directory, created with `O_CREATE|O_EXCL` (a file already at that name is an error, never truncated or reused), `fsync`. The random suffix keeps two handles in one process from colliding.
3. `rename` over the target (atomic on POSIX; on Windows Go's `os.Rename` calls `MoveFileEx` with `MOVEFILE_REPLACE_EXISTING`, with no `WRITE_THROUGH`: durability comes from the temp file's `fsync` before the rename). On Windows a rename can fail while another process (antivirus, indexer) briefly has the target open (access denied, sharing or lock violation); those errors are retried with backoff (1 ms doubling to 100 ms) for up to 2 s in total, after which the save fails with the file name only and the vault untouched. `key.enc`, `key.next.enc` and the unlock cache use the same retry, so promoting a staged key (rekey step 3) survives a scanner holding `key.next.enc` for a moment.
4. `fsync` the directory on POSIX.

If a save fails before it replaced anything, the snapshot it created is removed, so failed saves do not consume backup slots. If it fails after `vault.enc` was replaced but before `state.json` was, the snapshot is kept: it is the only copy of the previous consistent pair.

The repair of `state.json` on load (vault file ahead of the counter after a crash between the two writes) rewrites `state.json` atomically with no snapshot: it restates a counter the vault file already proves and is not a user mutation.

**Vault lock.** Every operation that reads or writes the vault, including load and repair, first creates `$QBIT_VAULT_HOME/vault.lock` with `O_CREATE|O_EXCL` (0600); the file holds the pid and an RFC3339 timestamp. Acquisition retries every few milliseconds for up to 5 s, then fails with the typed `ErrLocked` ("vault is busy"). A lock file older than 30 s, or stamped more than 30 s in the future (clock skew, a copied home), is presumed left by a crashed process: it is removed once and acquisition retried. The removal is serialized through a short-lived `<lock>.break` file (also `O_EXCL`) and the age is checked again under it, so a breaker cannot delete a lock that another process broke and re-took in between; a `.break` file older than 30 s (a breaker that crashed) is discarded. A live holder that exceeds 30 s still loses its lock, which is accepted. The lock is released on return, error or panic, and only if the file is still the one this handle wrote. Reads re-load from disk under the same lock, so they see other processes' writes.

A save of `vault.enc` also rewrites `state.json`; step 1 then copies **both** current files into the **same** `backups/<timestamp>/` directory before either is written, so every snapshot is a consistent (`vault.enc`, `state.json`) pair. The first save of a fresh vault has nothing to copy and creates no snapshot. Writes of a single file outside a vault save get their own snapshot directory.

**Agent config snapshots.** `internal/filemerge` (`ARCHITECTURE.md` § Config file editing) snapshots every host config file it is about to change (and the file as it is before a revert) into its own `backups/<timestamp>/<encoded absolute path>/` tree: `C:\Users\Ana\.claude\settings.json` is stored as `backups/<ts>/C/Users/Ana/.claude/settings.json`, a POSIX path without its leading slash, a UNC share under `UNC/`. Files are owner-only like the rest of `backups/`. A merge that changes nothing takes no snapshot. These directories share the vault's pruning: a receipt whose snapshot was pruned still reverts, by removing only our entries instead of restoring the copy.

Backups are pruned to the last 20 snapshots (a constant; `config.backups_keep` is planned and nothing reads a `config.yaml` yet), which for vault saves means the last 20 saves. `qbit-vault restore --from <ts>` swaps a backup back in (with its own backup of the current state first): it opens the snapshot's `vault.enc` with the current key or a retired one and saves that body as the **next** write under the current key, so the rollback counter moves forward instead of tripping `vault_corrupt`. It works over a corrupt or rolled-back live vault and takes the snapshot's `state.json` when the live one is unreadable. If `keys/retired.enc` cannot be read (an I/O error, not a bad seal) the restore reports that error instead of "no key opens this backup"; a retired list that cannot be opened still only means no older key to try. `grants.enc` is not part of a snapshot and is left alone.

## File permissions

| File | POSIX | Windows |
| --- | --- | --- |
| `$QBIT_VAULT_HOME/` | 0700 | owner-only ACL, inheritance disabled |
| `vault.enc`, `key.enc`, `grants.enc`, `audit.jsonl`, `audit.head`, `state.json` | 0600 | owner-only ACL |
| `backups/**` | 0600 | owner-only ACL |
| `remote/`, `keys/` | 0700 | owner-only ACL |
| `remote/*.enc`, `keys/retired.enc` | 0600 | owner-only ACL |
| `usage.enc` | 0600 | owner-only ACL |
| `run/`, `run/<random>/` | 0700 | owner-only ACL |
| `run/<random>/<n>` | 0600 | owner-only ACL |
| `bindings.yaml`, `dumpguard.yaml`, `config.yaml` (optional; `init` creates none of them) | 0600 | owner-only ACL |

`doctor` reports any file whose mode is wider than this.

**Enforcement.** `internal/perm` (`EnsureDir`, `EnsureFile`, `Check`) applies the table. `internal/vault` calls it as it creates things, before secret-bearing bytes are written or a temp file replaces a live one: the home directory on every locked operation that may create it, the lock files (`vault.lock`, `audit.lock`) right after they are created, each temp file before the rename over `vault.enc` or `state.json`, and the `backups/` directory, every snapshot directory and every snapshot file. On POSIX a path wider than 0700/0600 is tightened with `chmod`; stricter modes are left alone. On Windows the path gets a protected DACL (inheritance disabled) with a single allow entry for the current user's SID, set through `golang.org/x/sys/windows`; the home directory's entry is inheritable, so files created inside start out private. `Check` reports a Windows path as private when no access-allowed entry names another SID, the DACL is neither null (everyone) nor empty (nobody, not even this user, can open the file), it has no entries of an unsupported type, and the owner is the current user or Administrators (what an elevated process creates; the owner can always rewrite the DACL, any other owner makes the file not private). `EnsureFile` and `EnsureDir` repair a bad DACL; they do not change an owner. `internal/keychain` applies the same rule to `key.enc` (and its temp file, before any key bytes are written) and to the unlock cache.

## Grants: `grants.enc`

Metadata only; losing it loses permissions, never secrets. Stored in the same AEAD envelope as `vault.enc` (own nonce, `format: "qbit-vault-grants/1"` in the header), encrypted with the same master key, so a leaked copy does not reveal which secrets exist, which sessions used them or which repositories they belong to. Decrypted plaintext:

```json
{
  "grants": [
    { "id": "g_01J…", "name": "GITHUB_TOKEN", "layer": "global", "record_id": "9f2c…", "session": "pi:2f1c…", "scope": "session",
      "created_at": "…", "expires_at": "…", "consumed": false,
      "prompt_token_hash": "sha256:…" },
    { "id": "g_01K…", "name": "DATABASE_URL", "layer": "project:/home/me/shop-api", "record_id": "41ab…", "session": "", "scope": "project",
      "project_root": "/home/me/shop-api", "created_at": "…", "expires_at": null, "consumed": false }
  ],
  "tokens": [
    { "hash": "sha256:…", "name": "GITHUB_TOKEN", "layer": "global", "scope": "session", "session": "pi:2f1c…", "expires_at": "…" }
  ],
  "cooldowns": [
    { "name": "AWS_SECRET_ACCESS_KEY", "session": "pi:2f1c…", "until": "…" },
    { "name": "AWS_SECRET_ACCESS_KEY", "session": "", "layer": "global", "until": "…" }
  ]
}
```

`session` is empty and `expires_at` null for `project` scope. Timestamps are RFC 3339 UTC.

**File.** `grants.enc` is managed by `internal/vault` under the same `vault.lock` as `vault.enc`; the vault never interprets the body (`internal/grants` does). The envelope is the one of `vault.enc` (`internal/envelope`) with `format: "qbit-vault-grants/1"` in the header and in the AAD, so a `vault.enc` can never be opened as grants or the reverse. It has its own write counter, `grants_writes`, in `state.json` (unknown keys of `state.json` are preserved). A grants write seals the next body with `writes` = counter + 1, replaces `grants.enc` atomically (temp file, `fsync`, rename, owner-only like the other files), then records the counter in `state.json`. There are **no snapshots** of `grants.enc`: losing it loses permissions, never secrets, and restoring an old copy would revive revoked grants.

**Fail closed (L3).** A `grants.enc` that is missing is an empty store. One that cannot be trusted (malformed, altered, wrong key or wrong format) or whose `writes` is **behind** `grants_writes` (a rollback that would revive revoked grants) is also treated as an empty store, and the operation reports a `reset` to the CLI, which prints `warning: grants were reset (store unreadable or rolled back)` on stderr and appends an audit `warning` record with `detail: "grants reset"`. The next grants write replaces the bad file (`grants` and `describe` do it on first read). One that is **ahead** of the counter (a crash between the two writes, or a counter missing from `state.json`) is accepted and the counter repaired. The counter is not authenticated (THREAT_MODEL R8).

**Cooldowns.** `cooldowns` holds the names a session may not request again yet: a `request` the user denied, cancelled or let time out starts a 60 s cooldown for that `(name, session)` (R-CAP-05) and a 30 s cooldown for that `(name, layer)` that holds for **every** session (the entry has `layer` and an empty `session`), so a new session cannot re-prompt the same name at once. The layer is the one the value lives in, or, for a name that does not exist yet, every layer it could be saved in (global, and the project when the request comes from inside one); a request is refused while any of them is cooling. Both are purged when they end. The all-sessions entry is not listed in `policy.cooldowns`, which is per session. They live here because a broker call is a fresh process; like grants, losing them only lifts a restriction early.

**Tokens.** `tokens` holds the pending prompt tokens (see below): only the SHA-256 of a random 32-byte value, never the value. They expire after 2 minutes, are removed when redeemed (also when presented for the wrong request) and purged with expired grants.

`layer` is `global` or `project:<root>` and records **which record** the user granted. Evaluation for `exec(name, session, cwd)`:

1. Expired grants are purged on load.
2. Resolve `name` for `cwd` (§ Layers) to a record and its layer. Unknown → `unknown_secret`.
3. Only grants whose `name`, `layer` **and `record_id`** match the resolved record are considered. A grant on the global `DATABASE_URL` never injects the project `DATABASE_URL`, and the reverse.
4. `once`: matching `session`, not consumed → allow and mark consumed. The mark is a claim made under the grants lock; `exec` gives it back (clears it, or re-adds the grant if a purge already dropped it and it has not expired) when the command never started, so a once grant is spent only by a child that started.
5. `session`: matching `session` → allow.
6. `project`: `cwd` inside `project_root` → allow.
7. Otherwise `grant_required`.

Drop rules, all inside the same locked operation as the vault change (vault first, then grants): `rm`, `mv` and a value replacement (`set` over an existing record) drop the grants of that `(name, layer)`; `mv` drops those of both layers (an overwritten target's grants belonged to a value that is gone); **`relink` drops every grant of the old project layer and carries none to the new root** (the user grants again; relink can only narrow access); **`edit --sensitive` drops the record's `session` and `project` grants and keeps its `once` grants**. Other metadata edits keep their grants. A crash or failure between the vault write and the grants write can leave grants for a record that is gone. They are inert: a grant stores the `record_id` of the record it was granted for, and a re-created or value-replaced secret with the same name and layer has a new id, so the stale grant never matches it (evaluation says `grant_required`). The drop is cleanup, not what keeps the stale grant from authorizing the new record. A grant with no `record_id`, or a check with an empty id, matches nothing. As defence in depth, evaluation is also told whether the record is `sensitive` and then matches `once` grants only.

**Scope rules** (`internal/grants`). `once` and `session` need a host session; `project` stores `project_root` and no session, and never expires: for a project record it is the record's repository and covers it and everything below; for a global record it is the repository the user approved it in (the canonical root of that cwd), it covers exactly that repository root (a repository nested in it does not inherit it), it is part of the grant's identity (two repositories keep separate grants), and it is only created where the decision and the grant happen in one step (`request`, `manage replace`, `set --grant`, an interactive `grant`), never from a prompt token redeemed by another call. A `sensitive` record accepts `once` only; `project` scope outside a repository is refused with the message `project scope needs a repository: run it inside one` (still `scope_not_allowed`). `session` lives 12 hours by default (`--ttl` 1 minute to 24 hours); an unused `once` grant expires after 10 minutes and is claimed by the first matching check (spent for good once the child process exists; returned if it never did, and not duplicated when the user granted the same thing again meanwhile). Adding a grant replaces an identical `(name, layer, session, scope)` grant. A `project` grant also requires `cwd` to be inside `project_root`, on path boundaries (`/work/shop` does not cover `/work/shop-old`). The root a grant of a global record is bound to and the `cwd` it is compared with are computed the same way (`vault.ProjectRoot`: symlinks resolved, letter case folded on Windows and macOS), so any spelling of a subdirectory of the repository reaches it. `secret_list` decides its `grant` field with the same predicate (`grants.Lookup`, which never spends a `once` grant) for the caller's repository root, so a grant that exists but does not apply there is listed as `null`; when it is a project grant of another repository, or one that belongs to an earlier value of the record, `exec` says so in the refusal message and the listing in `grant_note` (issue #42).

`prompt_token_hash` records which prompt created the grant (the broker issues a one-time random token to its own prompt backend, and `grant` must present it; the hash is stored for audit). This is the mechanism behind "grants are user-UI-only". A token is 32 random bytes in base64url, bound to one `(names, layer, scope, session, ttl)`, where `names` is the sorted list of the fields of one prompt (one name for a single-field request; a multi-field token is redeemed for all its names at once, all-or-nothing, and creates one grant per record; the broker does this itself, and `set --stdin --fields` for the Pi host is planned), and, when issued for an existing record, to its `record_id` (a token issued for a value that does not exist yet, as with `set --grant`, binds name, layer, scope, session and ttl only), where an omitted ttl is the scope's default (12 hours for `session`) so it is part of the binding, valid for 2 minutes and for one use; an unknown, expired, reused or mismatched token (a token presented for a different request, TTL included, is burnt) is refused as `not_model_callable`. `qbit-vault prompt` is the issuer (slice 1.9, terminal backend; native dialogs in 1.10); `set --grant` interactive issues and redeems one in a single step, so its grant is audited as `prompt token` too. The CLI confirms a grant either with such a token (`--from-prompt-token`) or with a y/N answer on the **controlling terminal** (`/dev/tty`, `CONIN$`; never stdin).

## Audit log: `audit.jsonl`

One JSON object per line. Every record:

```json
{ "ts": "…", "seq": 1042, "prev": "sha256:<hash of previous line>", "event": "exec",
  "session": "pi:2f1c…", "host": {"name":"gentle-shell","version":"3.7.0"},
  "names": ["GITHUB_TOKEN"], "cwd": "/home/me/repo",
  "command": "gh release create v1.2.0 --notes-file CHANGELOG.md",   // redacted
  "exit_code": 0, "duration_ms": 1830, "redactions": 2,
  "hash": "sha256:<hash of this line without the hash field>" }
```

Events: `init`, `capture`, `grant`, `exec`, `manage`, `refusal`, `revoke`, `rm`, `mv`, `edit`, `relink`, `link`, `rekey`, `restore`, `uninstall`, `warning`, `prompt`, `remote`, `export`, `unlock`, `check`. An unknown event is refused when appending. A `check` record (an agent called `check`, issue #62) carries the names it described, the `layer` when they share one, `by: agent` and the envelope's `session`, and never a result field. `remote` records carry `detail` `registered`, `joined (pairing)`, `joined (recovery)`, `approved <device>`, `revoked <device>`, `recovery key rotated`, `conflict resolved`, `restored version N` or `logged out`, and never a code, a key or a server token; a sync round itself is not audited (it is not a user decision), except an applied conflict, which adds a `warning` (`detail: "sync conflict"`, names, layer).

**Fields.** In this order: `ts` (RFC 3339, nanoseconds, UTC), `seq` (1-based), `prev`, `event`, `session`, then the optional `host` (`{name, version}`), `names`, `layer` (`global` or `project:<root>`), `by`, `reason`, `cwd`, `refusal` (the refusal type), `scope`, `expires_at`, `command`, `exit_code`, `duration_ms`, `redactions`, `outcome`, `detail`, and finally `hash`. Optional fields are omitted when empty. The API takes secret **names** only; a name that does not match the secret-name rule is dropped (never written raw) and the record gets `detail: "invalid name"`.

**Chain.** `prev` is `sha256:` plus the hex SHA-256 of the previous line's raw bytes, without the newline; the first record's `prev` is `sha256:` plus 64 zeros. `hash` is `sha256:` plus the hex SHA-256 of the record's canonical JSON (fields in the order above) encoded with `"hash":""`, that is, with the hash value empty, not with the field removed. Editing a line breaks its own `hash`; deleting, inserting or reordering lines breaks the next `prev`.

**Anchor.** After each append, `audit.head` (`{"seq":N,"hash":"sha256:…","line":"sha256:…"}`) is replaced atomically (temp file, fsync, rename). `hash` is the `hash` field of record N; `line` is the SHA-256 of record N's raw line, which is exactly the `prev` the next record needs. Without the anchor, deleting the tail of the log would leave a chain that still verifies. If the log is missing or empty while the anchor has `seq` > 0, the next append does **not** restart at genesis: it continues with `seq` = anchor `seq` + 1 and `prev` = the anchor's `line`, so a deleted log stays visible. The same applies when the log is shorter than the anchor (its tail was removed): the next append continues from the anchor, not from the surviving last line, and the gap shows up as `bad_prev`. `--verify` reports `truncated` at line 1 for a missing or empty log with such an anchor, and for a log whose first record has `seq` ≠ 1 (the log starts after genesis). It also reports `truncated` when the log ends before the anchor and `head_mismatch` when the anchor does not match the record it names (`hash` and `line`), or is missing a field or unreadable; an anchor one record behind the log (a crash between the two writes) is fine, and a missing `audit.head` is valid only next to a log of at most one record (the crash between writing the first record and its head); next to two or more records it is `head_mismatch`, because a head is never more than one record behind the log. The anchor catches accidental truncation and naive deletion, not an attacker who rewrites both files (THREAT_MODEL R8).

**Appending.** Appends from any process serialize on `audit.lock` (the same lock-file mechanism as `vault.lock`, bounded wait, stale break). The writer reads the last line from the end of the file (a 64 KiB window), writes one line with `O_APPEND`, fsyncs, then writes the anchor. If the last line is malformed (partial, not JSON, longer than the window) the writer does not guess from it: it ends the partial line with a newline, sets `prev` to the hash of those raw bytes and `seq` to the anchor's `seq` plus one (without a readable anchor, the number of lines plus one), so `--verify` still reports the damage.

**Verify.** `qbit-vault audit --verify` walks every line and reports the first problem as `{line, seq, reason}`, with `reason` one of `bad_json`, `bad_hash` (the line is not exactly the canonical encoding of its fields, or its `hash` is wrong), `bad_prev`, `bad_seq`, `partial_line` (the last line lacks its newline), `truncated`, `head_mismatch`. A missing log is valid with 0 records; a missing anchor is valid only with at most one record (see Anchor). `init` writes the first record (`init`) and so the anchor; every vault made by a released version has one, so an upgrade raises no alarm, and a vault that somehow has records but no head gets it on its next audited write (`doctor` and `--verify` report `head_mismatch` until then).

**Who writes.** The CLI writes `init` (`detail` = keychain mode, only when a vault is created), `capture` (`set`: names, layer, `detail: "replaced"` when replacing a value, `reason: "manual entry"` for an interactive capture), `prompt` (`qbit-vault prompt`: names, `layer`, `scope` when a token was issued, `outcome` `issued`, `denied` or `cancelled` including a timeout; best effort; never the value, the token or the requester's reason), `rm`, `edit` (also written, with `detail: "revert"`, by `qbit-vault revert`; an agent's proposal is a `manage` record with `detail: "revert"`), `mv` (layer = destination, `detail: "global->project"` or `"project->global"`), `relink` (`cwd`) and one `refusal` record (type, and the secret name when it is valid) for every typed refusal a command returns, and for every refusal answered over `broker --op` or `mcp` to a request with a valid envelope (`session` = the envelope's, `by: agent`, no command, reason or value; a request that fails the envelope check has no session and writes nothing). `session` is `--session` or `cli`; `by` is `user`. A record never holds a value, a description, a binary list or command arguments. `grant` (names, layer, `scope`, `expires_at` when the grant expires, `detail` `terminal` or `prompt token`, `session` = the host session) and `revoke` (names when revoking by name, `layer` when a layer was named, `detail` `name|all|session revoked=N`) are written by `grant`, `set --grant` and `revoke`; a `warning` with `detail: "grants reset"` is written when `grants.enc` is reset. **`exec` (fail-closed, two phases).** `exec` appends a record with `outcome: "started"` (names, `layer` when every secret shares one, `cwd`, `command` redacted and cut to 2048 bytes, `detail: "hosts warning"` when a host advisory fired) before the child starts, inside the grants lock that consumes `once` grants; if the append fails nothing runs and nothing is consumed (refusal `internal`). After the child ends it appends `outcome: "finished"` with `exit_code`, `duration_ms`, `redactions` and `detail` `timeout` or `interrupted` when applicable (`outcome: "error"` when the runner failed); this one is best effort (stderr warning on failure). If the process was never created (the claim was given back) the `finished` record has `outcome: "error"`, `detail: "not started"` and no `exit_code`. Exec records carry no `by`. Values shorter than 8 bytes add a `warning` record per name (`detail: "short value"`). `manage` records arrive with their slice.

**Best effort (CLI).** The vault change is already committed when its record is written, so a failed append prints `warning: audit log write failed` to stderr and leaves the exit code and stdout alone. A home directory that does not exist has no audit log and is skipped silently. `revoke` is best effort too (it only narrows access). **`grant` is fail-closed (L4):** its `grant` record is appended before the grant is persisted, and if the append fails the grant is not created (refusal `internal`). **`exec` is fail-closed for its `started` record** and best effort for its `finished` one (L2).

`qbit-vault audit --tail 50`, `--since 24h`, `--name X`, `--event E`, `--json` (for the planned Gentle Shell widget); the log is read under `audit.lock`, so a reader never sees a half-written line, and it works without unlocking the vault.

The command text is passed through the redactor before being logged (a command that embeds a literal value, which should not happen, still never reaches the log).

**`as` map (secret files).** An `exec` record of a command that had a secret handed over as a file carries `"as": {"DEPLOY_KEY": "file"}` (vault name to `file`, or `env,file` when the same secret was handed both ways; absent when every secret was an env value). Names only, never the path or the content. When a secret file could not be wiped and removed after the command, the record also carries `"cleanup_failed": true` (absent otherwise); the next command that opens the vault removes it and `doctor` reports it (check `run`).

## Run directory: `run/`

The only place a secret value is written unencrypted, and only for a command that asked for a secret file (`exec` with `as: file` or `--secret-file`; THREAT_MODEL R26). Layout: `<home>/run/<random 128-bit hex>/<n>`, one directory per command and one file per secret, named by a counter (`0`, `1`, ...), never by the secret's name. The directory and each file are created owner-only (table above) before a byte is written. A file holds the stored bytes plus one `\n` when they do not end with one.

The command that made them removes them when it ends, after its process tree is gone: each file is overwritten with zeros, synced and removed, then the directory; a failed removal is retried once. A crash, power loss or kill leaves them, so every command that opens the vault first removes the directories under `run/` whose modification time is older than 70 minutes (the `timeout_ms` cap of 1 h plus 10 minutes), after wiping their files. The sweep goes by time only; it does not ask whether the owning process is alive, and it ignores anything that is not a directory. `doctor` opens the vault without sweeping, so it can report leftovers (`run`, `warn`). `run/` is never synced, exported, backed up or snapshotted.

## What a leaked directory reveals

If someone copies the whole `$QBIT_VAULT_HOME` (a stolen backup, a synced folder, a misconfigured share) but not the master key:

| File | Readable without the key | Contents an attacker learns |
| --- | --- | --- |
| `vault.enc`, `backups/**/vault.enc` | no (AEAD) | format, creation time, write counter |
| `grants.enc` | no (AEAD) | format, write counter |
| `key.enc` (passphrase mode) | only by brute-forcing the passphrase through Argon2id (64 MiB per guess) | the master key, if the passphrase is weak |
| `audit.jsonl` | yes | secret **names**, layers, sessions, redacted commands, timestamps. Never values. |
| `audit.head` | yes | the sequence number and hash of the newest audit record. No names, no values. |
| `state.json`, `config.yaml`, `bindings.yaml`, `dumpguard.yaml` | yes | installed hosts, versions, settings, device id and, with sync, server URL, account id, generation and version. No names, no values. |
| `remote/device.enc`, `remote/base.enc`, `keys/retired.enc`, `usage.enc` | no (AEAD) | format, write counter |

In keychain mode the key never sits in the directory; it lives in the OS keychain, unlocked only by the user's login session. The audit log stays cleartext on purpose: it is append-only and must be verifiable (`audit --verify`) even when the vault is locked or corrupt. Hiding names in the audit log too (keyed hashes) is a v2 candidate, see `ROADMAP.md`.

## `state.json`

```json
{
  "format": "qbit-vault-state/1",
  "vault_id": "uuid", "writes": 42, "device_id": "3fa1…", "grants_writes": 7,
  "hosts": {
    "claude-code": {
      "registered_at": "2026-10-16T08:15:00Z",
      "registered": ["mcp", "hooks"],
      "receipts": {
        "mcp": { "path": "/home/ana/.claude/settings.json", "snapshot": { "path": "/home/ana/.claude/settings.json", "existed": true, "backup": "/home/ana/.qbit-vault/backups/20261016T081500.000000000Z/home/ana/.claude/settings.json" }, "sha256": "…", "created": false, "exact": true },
        "hooks": { "path": "/home/ana/.claude/settings.json", "snapshot": { "…": "…" }, "sha256": "…", "created": false, "exact": false }
      }
    },
    "pi": {
      "registered_at": "2026-10-16T08:15:00Z",
      "registered": ["mcp"],
      "receipts": { "mcp": { "path": "/home/ana/.pi/agent/mcp.json", "…": "…" } }
    }
  }
  // with sync, also "remote": { … } (see below); the keychain mode is not stored (implied by key.enc)
}
```

**`hosts`** maps a host name (`[a-z0-9-]`, at most 32 characters) to its record: `registered_at` (first registration), `registered` (the step names that have a receipt, in adapter order) and `receipts`, one per **step** of the host adapter, keyed by the stable step name (`mcp`, `hooks`, `deny-list`, …; `internal/hosts`). `init` saves a host's record after every step that changed a receipt, so a failing step leaves the earlier steps recorded; a run that changes nothing does not write `state.json` at all. The section is read and written by `internal/vault` (`ReadHosts`, `WriteHost`) under the vault lock, like `remote`, and every other key of `state.json` is carried through untouched. A record holding a relative path is refused before anything is written; a `hosts` value that is not an object of records is `vault_corrupt`. Per-host extras such as the Pi extension version are not recorded yet (the extension is Phase 4).

Receipts are what `sync` re-applies, `doctor` compares and `uninstall` reverts; `uninstall` deletes a host's record only after its revert succeeded, and `uninstall --purge` removes the whole vault home, including this file, and the key's keychain entry. A receipt is the `internal/filemerge` `Receipt` of one edited file: absolute paths only (no `~`, Windows-portable), the snapshot handle taken before the change, the SHA-256 of the bytes written, `created` (the file did not exist before) and `exact` (the snapshot is the state immediately before our only change); `original` (the snapshot handle of the file before our first change, unchanged by re-applies; absent in receipts written before it existed, which then revert without pruning containers we emptied); `ARCHITECTURE.md` § Config file editing gives the revert rule. With remote sync, `state.json` also holds `device_id` and `remote` (`REMOTE_SYNC.md` § 11); `remote` is absent when the vault does not sync.

## Remote files

Only present once the vault syncs. Both use the `vault.enc` envelope with their own `format` and write counter in `state.json`, sealed with the master key, written under `vault.lock` with the atomic-write steps above, owner-only like the other files, and never snapshotted (they are rebuilt from the server).

| File | `format` | Content |
| --- | --- | --- |
| `remote/device.enc` | `qbit-vault-device/1` | this device's 32-byte secret `DK` (`REMOTE_SYNC.md` § 2) |
| `remote/base.enc` | `qbit-vault-base/1` | the body of the last remote version this device agreed with, the base of the three-way merge |

A missing or unreadable `base.enc` makes the next round merge with an empty base: nothing is lost, and keys changed on both sides become conflicts. A missing `device.enc` turns sync off with `remote_auth` until `remote join` runs again.

## Usage file: `usage.enc`

The last use of each record on this device (issue #62). `{"records": {"<record id>": {"last_used_at": "…", "last_exit_code": 0, "last_ok_at": "…"}}}` in the `vault.enc` envelope (`format: "qbit-vault-usage/1"`, sealed with the master key, written atomically under `vault.lock` with the steps above, owner-only). It is **not** in `vault.enc`: an `exec` never writes the vault, never takes a snapshot and never starts a sync round, which is why the history is a file of its own. It is local to the device: not synced, not in backups or snapshots, not in the export file, and a file older binaries do not know and ignore, with one exception: v1.4.1's `uninstall --purge` does not list `usage.enc` among the files of a vault home and refuses the directory (`error: refusing to delete this directory: it does not look like a vault home`, exit 1). It fails safe and deletes nothing; purge with the current version, or delete `usage.enc` first. A `rekey` made by an older binary leaves `usage.enc` sealed under the old key, so it reads as empty history. Entries are keyed by the **record id**, so a replaced or reverted value (new id) starts with no history, and entries of records that no longer exist are dropped on every write (the file is as large as the vault at most). It holds a time and a number per record and never the command, its arguments or output, the directory, the session or a value. It is written by every path that injects: `qbit-vault exec`, the contract `exec`, and a job when it ends; when the vault key was already dropped (a job or an MCP `exec`), the vault is reopened without asking, so in passphrase mode with no unlock cache that use is not recorded. A failure to read or write the file never fails a command or changes its output or exit code: it leaves a `warning` audit record (`detail: "usage not recorded"`), `doctor` warns when the file cannot be trusted (`usage.enc is unreadable`), and an unreadable file is empty history that the next use replaces. `rekey` re-seals it with the new key (best effort: losing it loses only this history), `uninstall --purge` removes it with the vault home, and deleting it is always safe. `list`, `doctor` and the TUI also read it for the unused-secrets notice (`QBIT_VAULT_UNUSED_DAYS`, CLI.md); the notice only reads, and nothing is written by it.

## Retired keys

`keys/retired.enc` (`format: "qbit-vault-retired/1"`, sealed with the current master key, written atomically like the other files) lists the master keys this vault used before, newest first: `{"keys":[{"generation":"local"|"<n>","key":"<base64>","retired_at":"…"}]}`, at most 20 entries (the oldest is dropped; backups are pruned to 20 saves by default, so an older key rarely opens anything). A file that cannot be opened is treated as empty: it only means no older key to try. **Limit:** unlike `vault.enc` and `grants.enc`, the file has a write counter in its AAD but none recorded in `state.json`, so an older valid copy of it is accepted (it can only drop the newest retired keys, making `restore` of the newest older backups fail, never exposing a key). Closing that needs a counter in `state.json` (a format change); until then it falls under THREAT_MODEL R8. `rekey`, a revocation and joining an account with a non-empty local vault add the key they replace, so `restore` can still open a backup made under an older key, and `audit --verify` can read anchors sealed under one. Entries are pruned with the backups that need them. A retired key is no weaker than the backups it opens: whoever holds the current key can already read them.

## Export file format

`qbit-vault export FILE` writes the offline backup: one file that restores the whole vault on any machine with `qbit-vault import --from-export FILE`, using only the file and the passphrase chosen at export time. It needs no server, no sync and no key from the machine it came from.

```json
{ "format": "qbit-vault-export/1", "cipher": "xchacha20poly1305", "created_at": "2026-11-06T12:00:00Z",
  "kdf": { "alg": "argon2id", "salt": "<base64, 16 bytes>", "t": 3, "m_kib": 131072, "p": 4 },
  "nonce": "<base64, 24 bytes>", "ct": "<base64 ciphertext>" }
```

- **Key.** Argon2id over the export passphrase and a random 16-byte salt, 32 bytes out. The parameters are written in the file: `t=3`, 128 MiB, `p=4`, twice the memory of the passphrase-mode `key.enc` (64 MiB), because this file leaves the machine and the passphrase is its only protection. A file whose parameters are out of bounds (`t` above 10, memory below 64 MiB or above 512 MiB, `p` above 16) is refused before Argon2 runs, so a crafted header cannot make `import` use more memory than that.
- **Seal.** The payload is sealed with the AEAD of `internal/envelope` (XChaCha20-Poly1305, fresh random nonce). The additional data is the canonical JSON of `format`, `cipher`, `created_at` and `kdf` (salt included), in that order, so a changed byte anywhere in the header, the nonce or the ciphertext fails to open. A wrong passphrase, a changed byte, a truncated file and an unknown format are one outcome (`cannot open the export: wrong passphrase or damaged file`): the file does not tell which.
- **Payload** (before sealing): `{"layers":[{"project":false,"records":[…]},{"project":true,"root":"<canonical root>","label":"<label>","records":[…]}]}` with one entry for the global layer and one per project layer, each record `{"name","value"(base64),"kind","description","sensitive","binaries","hosts","created_at","updated_at"}`. **Not included:** grants, prompt tokens and cooldowns, the audit log, backups, keychain material, remote and sync state, device keys, record ids and sync clocks (a restored record is a new record).
- **Writing.** Temp file in the target's directory, owner-only (`internal/perm`), fsync, rename over the target, directory fsync; the temp file is removed on every failure. An existing target is refused unless `--force`. The file is read back bounded to 64 MiB, and an export that would be larger is refused before writing (`the export would be larger than 64 MiB and could not be imported back`), so every file written can be imported.
- **Restoring.** `import --from-export` merges: each record returns to its layer (a project layer by root path, created if absent), replaces a same-name record whole (new id, grants dropped) and leaves every other record and grant alone. One locked write, one snapshot. See `CLI.md`.
- **Passphrase.** At least 12 characters, asked twice and read only through the prompt backend (never an argument, the environment, stdin or a file). It is not stored anywhere; lose it and the file is unreadable. The audit log records `export` with a count only.
