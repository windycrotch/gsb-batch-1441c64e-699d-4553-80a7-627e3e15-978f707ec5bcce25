# Coding agent setup

`AGENTS.md` holds shared repository instructions. Adapters keep that guidance
available across clients; the application has no model or agent dependency.

## Instruction loading

`CLAUDE.md` and `GEMINI.md` import `AGENTS.md`; Codex, Cursor, and Copilot
agents read it natively. Copilot surfaces without `AGENTS.md` support, such as
IDE code review, read `.github/copilot-instructions.md`, which summarizes the
same rules. For another client, load `AGENTS.md` through its
repository-instruction feature and confirm it was read before delegating work.
Provider settings still control tools, network access, permissions, and
available models.
<!-- forge:begin init -->

Checked against official documentation on November 7, 2026. These are
instruction-loading paths, not claims that every client passed the evaluations.

| Client | Repository guidance |
| --- | --- |
| Codex | Reads `AGENTS.md`; see [instruction discovery](https://learn.chatgpt.com/docs/agent-configuration/agents-md) |
| Claude Code | Native `AGENTS.md` support; this repository keeps a `CLAUDE.md` import for compatibility ([loading rules](https://code.claude.com/docs/en/memory#agentsmd)) |
| Gemini CLI | `GEMINI.md` imports `@./AGENTS.md`; use `/memory show` to inspect [loaded context](https://geminicli.com/docs/cli/gemini-md/) |
| Copilot | `AGENTS.md` for supported agents; `.github/copilot-instructions.md` for other [supported surfaces](https://docs.github.com/en/copilot/reference/custom-instructions-support) |
| Cursor | Uses root `AGENTS.md` as [project instructions](https://cursor.com/docs/rules#agentsmd) |
<!-- forge:end init -->

## Local setup

Use a patched supported Go release (minimum 1.26.11) and Git, then run:

```sh
go run ./cmd/dev bootstrap
go run ./cmd/dev doctor
go run ./cmd/dev check
```

Bootstrap builds the tools pinned in `tools/go.mod` and the linter pinned in
`tools/lint/go.mod` into `bin` with Go 1.27.4,
downloading that toolchain if needed. The first run needs network access.
Start your coding agent in the repository root and ask it to summarize the
instructions to confirm they loaded. For humans, `./bin/task` (Windows:
`./bin/task.exe`) offers the same commands as Task targets.

| Check | Extra requirement |
| --- | --- |
| `go run ./cmd/dev check` | None after dependency download and bootstrap |
| `go test -tags integration -count=1 ./...` | Docker or `FORGE_TEST_DATABASE_URL` |
| `go test -race ./...` | `CGO_ENABLED=1` and a C compiler |
| `go run ./cmd/dev ci` | Docker, C compiler, network for vulnerability data |

The fast check creates temporary Git repositories, replaces files, and starts
loopback HTTP servers. A sandbox must permit those operations. If it blocks
them, report the failed checks and run verification through the coordinator or
CI; keep the tests intact.

## Hosted environments

Run `go run ./cmd/dev bootstrap`, `go mod download`, and
`go -C tools mod download` and `go -C tools/lint mod download` during
environment setup. Cache Go's module and
build directories. Run the fast check before assigning a feature.

Without Docker, set `FORGE_TEST_DATABASE_URL` to a dedicated Postgres test
server. Its user needs database-creation permission; tests create and remove
isolated databases. Never use a production connection. Store credentials in
the environment's secret settings. If neither test backend is available,
report integration tests as unrun and use CI for that gate.

Plain chat sessions need a checkout and execution tools to run these checks.

## Parallel work

Use [the worktree workflow](workflows/parallel.md): workers own independent
modules, while one coordinator integrates shared contracts and wiring.

A handoff should state the behavior changed, checks run, and remaining limits.
