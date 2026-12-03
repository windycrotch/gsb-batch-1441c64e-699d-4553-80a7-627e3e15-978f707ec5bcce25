# Feature: project identity, relink hint, cross-layer duplicates, grouped list

Hardens how a project layer is tied to its repository (THREAT_MODEL R18) and makes the layers easier to read.
Exemption/traceability: no BCDD contract in this repository; the spec is `docs/PRD.md` (R-LAYER-01..05) and `docs/STORAGE.md` § Layers, both updated first.

## Specs

- S1. Point 1, "Detectar otro repo en la misma carpeta", with the user's choice "Pausar la capa hasta que confirmes (recomendado)": "No se usan sus secretos ni sus permisos hasta que corras un comando de confirmación".
- S2. Point 2, "Sugerir relink si moviste la carpeta": "Solo un aviso; casi sin riesgo".
- S3. Point 4, "Avisar valores duplicados".
- S4. "y tambien necesito que queden bien organizados y ordenados por proyectos o repo y globales."

## Tasks

| ID | Specs | Route | Change | Commit |
| --- | --- | --- | --- | --- |
| T1 | S1 | inline | Origin pause in `internal/vault` (`paused.go`: `ErrPaused`, `ErrNotPaused`, `Paused`, `PausedInfo`, `AcceptOriginWithGrants`, `Entry.Paused`; Resolve/List/ListAll and every write guarded), `paused_test.go` | 5b4c3bb |
| T1b | S1 | worker | CLI and docs for the pause: error mapping, project grants off for a paused root, `accept-origin` command, list marker and hint, request/set before prompting, skill, docs | 5b4c3bb |
| T2 | S2 | worker | Relink hint in human `list` for a layer whose folder is gone or holds another repository | f246599 |
| T3 | S3 | worker | Same-value dialog also compares the other layers | 8517ca2 |
| T4 | S4 | worker | Human `list` grouped by layer, sorted | f246599 |
| T5 | S1 | worker | Pause follow-ups (PR 1, branch `feat/origin-pause`): TUI paused marker, broker list `grant_note` for a paused root, `import` refuses a paused layer before asking, vault tests for every write guard | c709e97 |
| T6 | S3 | inline | Same-value dialog closing line fits a reminder-only dialog (PR 2) | 61facd5 |
| T7 | S1-S4 | inline | Two chained PRs: PR 1 origin pause (`feat/origin-pause`), PR 2 list, relink hint, duplicates (`feat/project-identity`, based on PR 1) | |

## Log

- L1. User: "continuemos mejorandolo si no hay nada para corregir.. algo que necesito entender es como se organizan las credenciales. por proyecto, global? por repositorio? por carpeta? como se indexa, como se evita duplicados?"
- L2. User: "mejoremos los puntos debiles pero antes explicame de manera sencilla que se haria"
- L3. User selected points 2, 4 and 1 (point 3, layers per subfolder, left out), added "y tambien necesito que queden bien organizados y ordenados por proyectos o repo y globales", and chose "Pausar la capa hasta que confirmes (recomendado)" for point 1.
- L4. Assumptions decided by the agent (the user may veto):
  - Pause (T1): a project layer is paused on this device when it has a stored `origin` and the repository at its root has a different origin, or none. A layer without a stored origin is never paused (nothing to compare). While paused, names stored in that layer do not resolve to the global layer (that would silently swap a project value for a global one): `exec` and `check` refuse them with `grant_required` and a message that names the change, so no new refusal type enters contract v1; project-scope grants of global records bound to that root do not apply either. Writing into the paused layer is refused.
  - Confirmation (T1): `qbit-vault accept-origin [DIR]`, user-only through the prompt backend like `link`; it stores the current origin and drops the layer's grants (like `relink`, it can only narrow access). The origin is shared through sync, so accepting it on one device can pause the layer on another device whose checkout still has the old remote; documented.
  - Relink hint (T2): human `list` only, on stderr, never automatic, same pattern as the `link` hint.
  - Duplicates (T3): the existing out-of-band same-value dialog (issue #62) also names matches in other layers (`NAME (layer)`); when every match is in another layer, "save anyway" is preselected. No duplicate report in `list` or `doctor`: an agent can run those, and value equality is information about values that `check` gives only behind a grant.
  - T1 vault decisions: `rm` from a paused layer is allowed (it narrows access); put, replace, edit, revert, import and a move into or out of the layer are refused with `ErrPaused`. Accepting drops the grants of the project layer (`DropLayer`); project grants of global records bound to that root apply again once accepted.
  - L5. Verify (gentle-ai-verify, Risk item 2) on T1/T1b: S1 pass, no value or origin leaks, no fallback to global. Fixed from its findings: M1 accept-origin now drops grants before storing the origin; L3 accept-origin refuses (`ErrOriginChanged`) when the origin changed after the question; L1 `grant` (CLI and broker), L5 `revert` and L2 `prompt` refuse a paused layer before any question (test `TestPausedGrantAndRevertRefuseBeforeAnyPrompt`, each guard proven by removing it); THREAT_MODEL R18 now says the pause does not stop whoever can write `.git/config`. Left as follow-ups: TUI shows no paused marker; broker list `grant_note` for a global record on a paused root still says "another directory".
  - Grouped list (T4): human `list` prints one section per layer (global, then this project, then other projects by label, unlinked last), names sorted inside each; `--json` unchanged.
- L6. User chose "Dos PRs encadenados (recomendado)" and, for the follow-ups, "Sí, en esta rama antes del PR".
- L7. Native review of the rebased range (lineage review-1c0882e8e7871126) approved with advisory findings: the merged T4/T5 table row (fixed); `MovedMatch` and unlinked layers (not applicable: unlinked layers are kept in `body.unlinked`, never in `Projects`); two unlinked layers with one label merge into one `list` section (accepted, follow-up; closed in PR #70 with `vault.Entry.LayerID`, see `odd/tasks/dialog-emphasis.md` L8).
- L8. Released as v1.6.0 (PR #69 changelog, tag on 8206abd); release workflow green after the user approved the `release-signing` environment; the sync server on Dokploy runs v1.6.0.
