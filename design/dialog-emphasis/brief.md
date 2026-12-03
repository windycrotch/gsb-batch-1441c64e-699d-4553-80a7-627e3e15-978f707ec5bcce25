# Brief: dialog emphasis (Windows dialog)

Feature: `odd/tasks/dialog-emphasis.md` (T1, S1-S4). Tokens: `design/system.md`. Today's dialog: `internal/prompt/native_powershell.go` (`psFormTop`), `dialogs.go`, `prompt.go` (`headerRows`).

## Task analysis

**Who and when.** A developer in the middle of another task (editor, terminal, an agent working) who is interrupted by a dialog that jumps in front of everything (TopMost). Two moments: an agent needs a credential and asks to save it, or the vault is locked and the passphrase is needed so an agent can continue. The developer did not choose to open it and has a few seconds of attention; sometimes several dialogs from different projects follow each other.

**The one job.** Decide in one glance and then act: type the value, or decline. The glance must answer three questions, in this order:

1. **What is being asked**: unlock the vault, or save a secret (or allow use of one).
2. **Which credential**: the name, for example `GITHUB_TOKEN`.
3. **Where it goes**: the layer, `project shop-api` or `all projects`.

Who asks and why are context for the decision, read second. Today all eight rows (Who, Secret, Why, Saved in, About, Already saved, Field, Value) have the same weight, so the three that matter are found by reading.

**What must be seen first.** The verb, the name and the layer, before the input. The input and the buttons are found by position and need no emphasis. The mistake that costs most is typing a credential into the wrong layer, or accepting a dialog that is not the one the user expects, so the layer is the one fact whose wrong reading is expensive: `all projects` is the wider reach and gets its own color (amber, with words).

**Natural shape of the information.** A short statement, not a table: "(verb) (name) (into layer)". The reference data (who, why, already saved, value is new or replaces) is a table. The three emphasized facts are one sentence; the rest is a list. Directions differ in how they place that sentence: as a banner on top (01), as two promoted rows of the existing grid (02), or split between hero name on top and destination strip next to the button (03).

## Constraints

- System fonts only: emphasis is weight (Segoe UI Semibold/Bold), size, spacing and a token color. Names of typefaces are not needed here; the dialog is native WinForms.
- Never color alone: the layer always carries its words. Never a secret value on screen; the dots are mask characters and the names are examples.
- Requester text (who, why) stays escaped and unstyled; only fixed text, names and labels get emphasis (AGENTS.md invariants 1 and 9).
- Degradation: tty gets ANSI bold only on a terminal and not with `NO_COLOR`; kdialog gets `<b>` after escaping; zenity (`--no-markup`) and osascript get structure only: own line, quotes, a `>>` marker. Each artboard shows the three.

## States in every artboard

Vault unlock, single credential capture (project and all projects, the second replacing a saved value), two-field form, grant (scope options), and the error state (confirmation passphrase mismatch, input cleared).

## Directions

| File | Composition |
| --- | --- |
| `01-sentence-banner.html` | Banner on top reads as a sentence; details below as quiet rows. |
| `02-bold-grid.html` | Keeps today's grid; promotes Secret and Saved in; heading becomes the verb. |
| `03-destination-strip.html` | Name as hero; destination as a full-width strip beside the buttons. |

## Observations for implementation (not decided)

- The primary button `#2E9BE0` with white text is about 3:1; `#1C6E9E` (system token) passes 4.5:1. The artboards use the latter.
- Windows title bar and the minimize/close box are drawn by the OS; the artboards imitate them in dark.
- Gaps: unlock has no layer, so 02 adds a "Needed for" row and 03 puts the verb in the hero. The unlock dialog today only has text; it does not receive the credential name unless the caller passes it (the `unlock.wants` text does, `unlock.none` does not).
