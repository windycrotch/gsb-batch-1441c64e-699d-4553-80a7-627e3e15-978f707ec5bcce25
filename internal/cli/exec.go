package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/qbitdevz/qbit-vault/internal/audit"
	"github.com/qbitdevz/qbit-vault/internal/dumpguard"
	"github.com/qbitdevz/qbit-vault/internal/grants"
	"github.com/qbitdevz/qbit-vault/internal/redact"
	"github.com/qbitdevz/qbit-vault/internal/refusal"
	"github.com/qbitdevz/qbit-vault/internal/runner"
	"github.com/qbitdevz/qbit-vault/internal/secret"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

const (
	maxExecSecrets  = 16
	maxCommandBytes = 16 << 10
	minExecTimeout  = time.Second
	maxExecTimeout  = time.Hour
	// auditCommandLimit bounds the command text kept in an audit record so a
	// line always fits the 64 KiB window the audit writer reads back, even
	// when every byte is JSON-escaped.
	auditCommandLimit = 2048
	// exitInterrupted is the exit code after SIGINT or SIGTERM (128+2).
	exitInterrupted = 130
)

const (
	outcomeStarted  = "started"
	outcomeFinished = "finished"
	outcomeError    = "error"
)

// cleanupWarning is printed when a temporary secret file could not be removed.
const cleanupWarning = "warning: a temporary secret file could not be removed; it is removed by the next command that opens the vault, or run 'qbit-vault doctor'\n"

// runCommand starts the child; tests replace it.
var runCommand = runner.Run

// msgNoPosixShell is the fixed answer when a command names bash or sh on a
// Windows machine that has no Git for Windows. WSL is never the fallback.
const msgNoPosixShell = "bash and sh need Git for Windows, which was not found; WSL is not used (name its bash by absolute path to use it)"

// builtins are shell builtins that start no process of their own; they do not
// count against a binaries allowlist (L3).
var builtins = map[string]bool{
	"cd": true, "pushd": true, "popd": true, "true": true, "false": true, ":": true, "exit": true,
	"test": true, "[": true, "[[": true, "export": true, "unset": true, "shift": true,
}

// execSecret maps a vault secret to the variable the child sees.
type execSecret struct {
	env, name string
	// file: the variable holds the path of a private file with the value.
	file bool
}

// parseSecretFlag reads NAME or ENV=NAME (docs/CLI.md § Exec).
func parseSecretFlag(v string) (execSecret, bool) {
	env, name, found := strings.Cut(v, "=")
	if !found {
		env, name = v, v
	}
	if !vault.ValidName(env) || !vault.ValidName(name) {
		return execSecret{}, false
	}
	return execSecret{env: env, name: name}, true
}

type execFlags struct {
	secrets []string
	files   []string
	timeout time.Duration
	shell   string
	cwd     string
	stream  bool
}

// execPlan is a validated invocation.
type execPlan struct {
	secrets []execSecret
	names   []string // distinct vault names, in the order given
	command string
	timeout time.Duration
	shell   runner.Shell
	dir     string // canonical working directory
}

func newExec(g *globals) *cobra.Command {
	var f execFlags
	cmd := &cobra.Command{
		Use:   "exec [--session <host>:<id>] --secret [ENV=]NAME ... [--secret-file ENV=NAME ...] [--timeout 10m] [--shell auto|sh|bash|cmd|pwsh] [--cwd DIR] [--stream] -- <command...>",
		Short: "Run a command with granted secrets injected into that child only",
		Long: `Run a command with granted secrets injected into that child only.

Without --session only a project grant applies: it is keyed by the repository,
not by a session, so no id is needed (for example to run a long job as a host
background job). A once or session grant belongs to the session it was granted
to; exec needs --session <host>:<id> with that same id to use it, and refuses
with grant_required otherwise. A sensitive secret only allows a once grant, so
it needs --session. No grant is created, widened or consumed by leaving the
flag out.

--session (or $` + envSession + `) must match ` + sessionRE.String() + `.
The id is the one the host gives its own session: the MCP server uses
$` + envSession + ` or a generated mcp:<16 hex>, and the Pi extension passes pi:<id>.
A shell the host starts does not receive it. 'qbit-vault grants --json' shows
the session of every once and session grant that is live.

The secrets are looked up from the project of the working directory, or of
--cwd when given, and the command runs there. A linked Git worktree has the
project of its main clone. --cwd selects both the directory the command runs
in and the project that applies.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := g.planExec(cmd, args, f)
			if err != nil {
				return err
			}
			return g.runExec(cmd, plan, f.stream)
		},
	}
	fl := cmd.Flags()
	fl.StringArrayVar(&f.secrets, "secret", nil, "secret to inject, NAME or ENV=NAME (repeatable, at most 16)")
	fl.StringArrayVar(&f.files, "secret-file", nil, "secret to hand over as the path of a private temporary file, ENV=NAME (repeatable, at most 8; counts toward the 16)")
	fl.DurationVar(&f.timeout, "timeout", 10*time.Minute, "wall-clock limit, 1s to 1h")
	fl.StringVar(&f.shell, "shell", "auto", "auto, sh, bash, cmd or pwsh")
	fl.StringVar(&f.cwd, "cwd", "", "working directory (default: the current one)")
	fl.BoolVar(&f.stream, "stream", false, "with --json, print NDJSON chunks as the output arrives")
	return cmd
}

// planExec validates everything that needs no vault.
func (g *globals) planExec(cmd *cobra.Command, args []string, f execFlags) (execPlan, error) {
	var p execPlan
	switch n := len(f.secrets); {
	case n == 0 && len(f.files) == 0:
		return p, usageError{"at least one --secret is required"}
	case n > maxExecSecrets:
		return p, usageError{"at most 16 --secret flags"}
	case len(f.files) > runner.MaxFiles:
		return p, usageError{"at most 8 --secret-file flags"}
	case n+len(f.files) > maxExecSecrets:
		return p, usageError{"at most 16 --secret and --secret-file flags together"}
	}
	seenEnv, seenName := map[string]bool{}, map[string]bool{}
	type flagged struct {
		raw  string
		file bool
	}
	var all []flagged
	for _, raw := range f.secrets {
		all = append(all, flagged{raw, false})
	}
	for _, raw := range f.files {
		all = append(all, flagged{raw, true})
	}
	for _, fl := range all {
		raw, flag := fl.raw, "--secret"
		s, ok := parseSecretFlag(raw)
		if fl.file {
			flag = "--secret-file"
			// A file needs its variable named: ENV=NAME.
			ok = ok && strings.Contains(raw, "=")
			s.file = true
		}
		if !ok {
			if fl.file {
				return p, usageError{"invalid --secret-file: use ENV=NAME with valid names"}
			}
			return p, usageError{"invalid --secret: use NAME or ENV=NAME with valid names"}
		}
		if seenEnv[s.env] {
			return p, usageError{"duplicate environment variable in " + flag}
		}
		if err := checkStartupEnv(s.env); err != nil {
			return p, err
		}
		seenEnv[s.env] = true
		p.secrets = append(p.secrets, s)
		if !seenName[s.name] {
			seenName[s.name] = true
			p.names = append(p.names, s.name)
		}
	}
	if f.timeout < minExecTimeout || f.timeout > maxExecTimeout {
		return p, usageError{"invalid --timeout: must be between 1s and 1h"}
	}
	p.timeout = f.timeout
	switch sh := runner.Shell(f.shell); sh {
	case runner.ShellAuto, runner.ShellSh, runner.ShellBash, runner.ShellCmd, runner.ShellPwsh:
		if err := runner.CheckShell(sh); err != nil {
			return p, usageError{"shell not available on this system"}
		}
		p.shell = sh
	default:
		return p, usageError{"invalid --shell: must be auto, sh, bash, cmd or pwsh"}
	}
	dash := cmd.ArgsLenAtDash()
	switch {
	case dash < 0:
		return p, usageError{"missing command: put it after --"}
	case dash > 0:
		return p, usageError{"unexpected arguments"}
	}
	// The words after -- become one command for the shell (joinCommand).
	p.command = joinCommand(args, runner.Resolve(p.shell))
	if strings.TrimSpace(p.command) == "" || len(p.command) > maxCommandBytes {
		return p, usageError{"command must be 1 to 16384 bytes"}
	}
	dir := f.cwd
	if dir == "" {
		var err error
		if dir, err = getwd(); err != nil {
			return p, err
		}
	}
	abs, err := filepath.Abs(dir)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return p, usageError{"invalid --cwd: not a directory"}
	}
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return p, usageError{"invalid --cwd: not a directory"}
	}
	p.dir = abs
	return p, nil
}

// foldPath mirrors the vault's root canonicalization for a directory that is
// not inside a repository.
func foldPath(p string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

// auditExec appends an exec record. Exec records carry no `by`: the actor is
// the host's session, not the user at a keyboard.
func (g *globals) auditExec(r audit.Record) error {
	if r.Session == "" {
		r.Session = g.Session
	}
	if r.Session == "" {
		r.Session = cliSession
	}
	return audit.Append(g.Home(), r)
}

// grantGate evaluates the grants of every injected record (STORAGE.md §
// Grants evaluation) and refuses with the first missing one. With a nil
// started it only looks: nothing is consumed or written. With a started
// record it consumes the once grants and appends that record inside the
// grants lock (L2, L7), so a failed append consumes nothing and nothing runs.
//
// Consuming a once grant is a claim: it is taken here, atomically under the
// lock, so two execs cannot both use one grant, and it is returned to the
// caller, who gives it back (releaseOnce) if the command turns out never to
// start. The claim is the only moment a once grant changes hands; nothing
// else touches it.
func (g *globals) grantGate(stderr io.Writer, s *session, recs []vault.Entry, cwd string, started *audit.Record) (claimed []grants.Grant, err error) {
	err = g.mutateGrants(stderr, s, func(st *grants.Store) (bool, error) {
		work := &grants.Store{
			Grants: append([]grants.Grant(nil), st.Grants...),
			Tokens: append([]grants.Token(nil), st.Tokens...),
		}
		now, mutated := clock(), false
		var taken []grants.Grant
		for _, e := range recs {
			d, m := grants.Check(work, e.Name, e.Layer.Key(), e.Record.ID, e.Record.Sensitive, g.Session, cwd, now)
			mutated = mutated || m
			if !d.Allowed {
				return false, grantRefusalAt(cwd, e.Name, d.Why, g.Session)
			}
			if d.Once != nil {
				taken = append(taken, *d.Once)
			}
		}
		if started == nil {
			return false, nil
		}
		if err := g.auditExec(*started); err != nil {
			return false, refusal.New(refusal.Internal, "")
		}
		st.Grants, st.Tokens = work.Grants, work.Tokens
		claimed = taken
		return mutated, nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// grantCwdOf is the directory grants are evaluated for: the root of the
// repository dir is in, else dir itself, in the same canonical form the root
// was bound to when a project grant of a global secret was approved
// (vault.ProjectRoot). exec and the broker's list both use it, so they agree.
//
// When the layer of that root is paused (its repository's origin changed,
// STORAGE.md § Layers) it returns pausedCwd instead, which no project grant
// covers: project grants of global records bound to the root do not apply
// until the user accepts the new origin.
func grantCwdOf(v *vault.Vault, dir string) (string, error) {
	root, ok, err := vault.ProjectRoot(dir)
	if err != nil {
		return foldPath(dir), err
	}
	if ok {
		if paused, err := v.Paused(root); err != nil {
			return "", err
		} else if paused {
			return pausedCwd, nil
		}
		return root, nil
	}
	return foldPath(dir), nil
}

// searchedNote says which layers an exec looked in, in the terms `list` uses
// for the project: its label, or that no project applies here. Human output
// only (the label is a directory name).
func searchedNote(dir string) string {
	if l, err := vault.ProjectLayer(dir); err == nil {
		return " (searched: project " + oneLine(l.Label) + ", global)"
	}
	return " (searched: global; no project applies here)"
}

// grantRefusal is grant_required, saying what the user must do when a grant
// exists but does not apply here (issue #42). It names no path and no value.
// With no session (exec without --session, issue #64) no once or session grant
// can apply, so a refusal that has no other explanation says so.
// pausedCwd is the directory grants are evaluated for when the repository's
// project layer is paused: no grant is bound to it.
const pausedCwd = "\x00paused"

func grantRefusal(name string, why grants.Why, session string) refusal.Refusal {
	r := refusal.New(refusal.GrantRequired, name)
	if why == grants.WhyNone && session == "" {
		return r.WithMessage(name + " has no project grant; a once or session grant needs --session <host>:<id>").WithHint(refusal.HintNeedsSession)
	}
	switch why {
	case grants.WhyOtherDirectory:
		return r.WithMessage(name + " has a project grant for another directory; call secret_request").WithHint(refusal.HintGrantNotApplying)
	case grants.WhyOtherRecord:
		return r.WithMessage(name + " has a grant for an earlier value of it; call secret_request").WithHint(refusal.HintGrantNotApplying)
	}
	return r
}

// grantRefusalAt is grantRefusal for grants evaluated at cwd: a project grant
// that exists but does not apply because the repository's layer is paused is
// the paused refusal, not an invitation to ask for a new grant.
func grantRefusalAt(cwd, name string, why grants.Why, session string) refusal.Refusal {
	if cwd == pausedCwd && why == grants.WhyOtherDirectory {
		return pausedRefusal(name)
	}
	return grantRefusal(name, why, session)
}

// releaseOnce gives back the once grants an exec claimed when its command
// never started. A child that started, whatever its exit code, keeps them
// spent. Best effort: if the grants cannot be written the grants stay spent,
// which is the safe side.
func (g *globals) releaseOnce(stderr io.Writer, s *session, claimed []grants.Grant) {
	if len(claimed) == 0 {
		return
	}
	_ = g.mutateGrants(stderr, s, func(st *grants.Store) (bool, error) {
		changed := false
		for _, c := range claimed {
			changed = grants.Restore(st, c, clock()) || changed
		}
		return changed, nil
	})
}

// truncateUTF8 cuts s to at most n bytes on a character boundary.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "...[truncated]"
}

// execRun is an exec that has passed everything that can refuse it: the
// secrets are resolved, the grants checked, the command cleared by the dump
// guard and the binary rules, the redactor built, the once grants claimed and
// the started record appended. No process exists yet. It is the single path
// of `qbit-vault exec`, the contract's `exec` and the MCP jobs, so a fix
// to any step applies to all of them. The caller must call close exactly once.
type execRun struct {
	g       *globals
	s       *session
	stderr  io.Writer
	p       execPlan
	recs    []vault.Entry
	red     *redact.Redactor
	rec     audit.Record
	claimed []grants.Grant
	// spec is what runs; the caller sets its output (Stdout, Stderr) and may
	// set OnStart before run.
	spec       runner.Spec
	notStarted bool
	// dropped is set when dropVault wiped the session's key.
	dropped bool
}

// prepareExec runs steps 1 to 8 of docs/CLI.md § Exec. On any failure it
// releases what it took (nothing is claimed after a failure) and the error is
// the refusal. With a nil error the caller owns the result.
func (g *globals) prepareExec(stderr io.Writer, p execPlan) (x *execRun, err error) {
	// The CLI and the broker both come through here: neither may inject a
	// name that changes how the child starts (A4).
	for _, sc := range p.secrets {
		if err := checkStartupEnv(sc.env); err != nil {
			return nil, err
		}
	}
	s, err := g.openSession()
	if err != nil {
		return nil, err
	}
	x = &execRun{g: g, s: s, stderr: stderr, p: p, notStarted: true}
	defer func() {
		if err != nil {
			x.close()
			x = nil
		}
	}()

	// 1. Resolve every secret from the working directory (S6).
	byName := map[string]vault.Entry{}
	for _, name := range p.names {
		e, err := findEntry(s, name, layerFlags{}, p.dir)
		if err != nil {
			g.searched = searchedNote(p.dir)
			return x, err
		}
		x.recs = append(x.recs, e)
		byName[name] = e
	}
	recs := x.recs
	grantCwd, err := grantCwdOf(s.v, p.dir)
	if err != nil {
		return x, mapErr(err, "")
	}

	// 2. Grants, without consuming anything yet.
	if _, err := g.grantGate(stderr, s, recs, grantCwd, nil); err != nil {
		return x, err
	}

	// 3. Dump guard, over the names the child will see.
	guard, err := dumpguard.Load(g.Home())
	if err != nil {
		var pe *dumpguard.ParseError
		if errors.As(err, &pe) && pe.Line > 0 {
			return x, refusal.New(refusal.Internal, "").WithMessage(fmt.Sprintf("dumpguard.yaml is invalid at line %d", pe.Line))
		}
		return x, refusal.New(refusal.Internal, "").WithMessage("dumpguard.yaml cannot be read")
	}
	injected := make([]string, len(p.secrets))
	for i, sc := range p.secrets {
		injected[i] = sc.env
	}
	// cmd and pwsh quote and separate differently from POSIX, which is what
	// Segments models: the raw text is tested as well (F1).
	eff := runner.Resolve(p.shell)
	foreign := eff == runner.ShellCmd || eff == runner.ShellPwsh
	hit, refused := guard.Explain(p.command, injected)
	if !refused && foreign {
		hit, refused = guard.ExplainRaw(p.command, injected)
	}
	if refused {
		return x, refusal.NewDump(refusal.Rule(hit.Class), hit.Segment)
	}
	var fileEnvs []string
	for _, sc := range p.secrets {
		if sc.file {
			fileEnvs = append(fileEnvs, sc.env)
		}
	}
	if fileReadRefused(p.command, fileEnvs, foreign) {
		return x, refusal.NewDump(refusal.ValuePrint, -1)
	}

	// 4. Binary allowlist: every program the shell may start (L3).
	programs := dumpguard.Binaries(p.command)
	if foreign {
		// Fail closed: the segments above follow POSIX grammar, so under cmd
		// or pwsh an allowlist only admits one simple command (F1).
		prog, simple := dumpguard.SimpleProgram(string(eff), p.command)
		programs = []string{prog}
		for _, e := range recs {
			if len(e.Record.Binaries) > 0 && !simple {
				return x, refusal.New(refusal.ScopeBinary, e.Name)
			}
		}
	}
	for _, e := range recs {
		if len(e.Record.Binaries) == 0 {
			continue
		}
		allowed := map[string]bool{}
		for _, b := range e.Record.Binaries {
			allowed[dumpguard.ProgramName(b)] = true
		}
		for _, prog := range programs {
			if prog == dumpguard.Ambiguous || (!builtins[prog] && !allowed[prog]) {
				return x, refusal.New(refusal.ScopeBinary, e.Name)
			}
		}
	}

	// 4b. On Windows a bare bash or sh is Git's, never the WSL launcher; with
	// no Git for Windows the command cannot run (D1).
	if runtime.GOOS == "windows" && !runner.PosixShellAvailable() && dumpguard.InvokesBare(p.command, "bash", "sh") {
		return x, refusal.New(refusal.Internal, "").WithMessage(msgNoPosixShell)
	}

	// 5. Hosts are advisory (R-EXEC-08): the audit notes it, the run goes on.
	hostsWarning := false
	for _, e := range recs {
		hostsWarning = hostsWarning || hostsOutside(p.command, e.Record.Hosts)
	}

	// 6. Redactor over every injected value.
	values := make([]secret.Secret, len(recs))
	for i, e := range recs {
		values[i] = e.Record.Value
	}
	x.red, err = redact.New(values)
	if err != nil {
		x.red = nil
		return x, refusal.New(refusal.Internal, "")
	}
	for _, n := range x.red.Warnings() {
		g.record(stderr, audit.Record{Event: audit.EventWarning, Names: []string{n}, Detail: "short value"})
	}
	shown, _ := x.red.Bytes([]byte(p.command))
	if shown == nil {
		return x, refusal.New(refusal.Internal, "")
	}

	// Everything that can fail before the child exists is resolved before the
	// once grants are claimed.
	scrub, err := g.vaultNames(s)
	if err != nil {
		return x, err
	}

	// 7. Claim once grants and append the started record, fail-closed (L2).
	x.rec = audit.Record{
		Event: audit.EventExec, Names: p.names, Layer: sharedLayer(recs), Cwd: p.dir,
		Command: truncateUTF8(string(shown), auditCommandLimit), Outcome: outcomeStarted,
	}
	asFile, asEnv := map[string]bool{}, map[string]bool{}
	for _, sc := range p.secrets {
		if sc.file {
			asFile[sc.name] = true
		} else {
			asEnv[sc.name] = true
		}
	}
	for n := range asFile {
		if x.rec.As == nil {
			x.rec.As = map[string]string{}
		}
		x.rec.As[n] = audit.AsFile
		if asEnv[n] {
			x.rec.As[n] = audit.AsEnv + "," + audit.AsFile
		}
	}
	if hostsWarning {
		x.rec.Detail = "hosts warning"
	}
	x.claimed, err = g.grantGate(stderr, s, recs, grantCwd, &x.rec)
	if err != nil {
		return x, err
	}

	// 8. The spec of the run.
	x.spec = runner.Spec{
		Command: p.command, Shell: p.shell, Dir: p.dir, Timeout: p.timeout, Redactor: x.red,
		Env: map[string]secret.Secret{},
	}
	for _, sc := range p.secrets {
		if sc.file {
			if x.spec.Files == nil {
				x.spec.Files = map[string]secret.Secret{}
			}
			x.spec.Files[sc.env] = byName[sc.name].Record.Value
			continue
		}
		x.spec.Env[sc.env] = byName[sc.name].Record.Value
	}
	if x.spec.Files != nil {
		x.spec.Home = g.Home()
	}
	x.spec.ScrubNames = scrub
	if stdinOverride != nil {
		x.spec.Stdin = stdinOverride
	}
	if g.execStdin != nil {
		// The broker's own stdin is the request (or the MCP stream): the
		// child never inherits it.
		x.spec.Stdin = g.execStdin
	}
	return x, nil
}

// run starts the child and waits for it, then appends the finished record
// (best effort, step 9). A once grant claimed by prepareExec stays spent only
// if the child was created.
func (x *execRun) run(ctx context.Context) (runner.Result, error) {
	res, runErr := runCommand(ctx, x.spec)
	x.notStarted = !res.Started
	x.recordUse(res)

	fin := audit.Record{
		Event: audit.EventExec, Names: x.p.names, Layer: x.rec.Layer, Outcome: outcomeFinished,
		ExitCode: &res.ExitCode, Redactions: res.Redactions, CleanupFailed: res.CleanupFailed,
	}
	ms := res.Duration.Milliseconds()
	fin.DurationMS = &ms
	switch {
	case !res.Started:
		fin.Outcome, fin.Detail, fin.ExitCode = outcomeError, "not started", nil
	case res.TimedOut:
		fin.Detail = "timeout"
	case runErr != nil && errors.Is(runErr, context.Canceled):
		fin.Detail = "interrupted"
	case runErr != nil:
		fin.Outcome = outcomeError
	}
	if err := x.g.auditExec(fin); err != nil {
		_, _ = io.WriteString(x.stderr, auditWriteWarning)
	}
	if res.CleanupFailed {
		_, _ = io.WriteString(x.stderr, cleanupWarning)
	}
	return res, runErr
}

// recordUse notes the end of a command that had these records injected in the
// local usage file (STORAGE.md § Usage file; issue #62): the time, the exit
// code and, for exit 0, the time of the last success. It never writes the
// vault, and a failure never reaches the caller: exec's output and exit code
// are unchanged; the failure is a `warning` audit record and `doctor` reports
// a file that cannot be read. After dropVault the key is gone, so the vault is
// reopened without asking (nothing when that would need a passphrase).
func (x *execRun) recordUse(res runner.Result) {
	if !res.Started || len(x.recs) == 0 {
		return
	}
	ids := make([]string, 0, len(x.recs))
	for _, e := range x.recs {
		ids = append(ids, e.Record.ID)
	}
	fail := func() {
		x.g.record(io.Discard, audit.Record{Event: audit.EventWarning, Names: x.p.names, Detail: "usage not recorded"})
	}
	s := x.s
	if x.dropped {
		var err error
		if s, err = x.g.openSessionQuiet(); err != nil {
			fail()
			return
		}
		defer s.close()
	}
	if err := s.v.RecordUses(ids, clock(), res.ExitCode); err != nil {
		fail()
	}
}

// dropVault wipes what a command that is already running no longer needs from
// this process: the vault key and the stored values (the child has its
// copies in its environment, the redactor its own). Only the once grants of a
// command that never started need the session, and that is not this case.
func (x *execRun) dropVault() {
	x.dropped = true
	wipeEntries(x.recs)
	if x.s != nil {
		x.s.close()
	}
}

// close gives back the once grants of a command that never started, then
// wipes the values, the redactor and the vault key. A failed prepareExec
// calls it itself.
func (x *execRun) close() {
	if x.s != nil && x.claimed != nil && x.notStarted {
		x.g.releaseOnce(x.stderr, x.s, x.claimed)
	}
	x.claimed = nil
	if x.red != nil {
		x.red.Wipe()
	}
	wipeEntries(x.recs)
	if x.s != nil {
		x.s.close()
	}
}

func (g *globals) runExec(cmd *cobra.Command, p execPlan, stream bool) error {
	stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	x, err := g.prepareExec(stderr, p)
	if err != nil {
		return err
	}
	defer x.close()

	// 8. Run.
	captured := g.JSON && !stream
	switch {
	case !g.JSON:
		x.spec.Stdout, x.spec.Stderr = stdout, stderr
	case stream:
		w := newChunkWriters(stdout)
		x.spec.Stdout, x.spec.Stderr = w.stdout, w.stderr
	}
	ctx, stop := signal.NotifyContext(commandContext(cmd), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, runErr := x.run(ctx)
	ms := res.Duration.Milliseconds()

	// 10. Report.
	switch {
	case errors.Is(runErr, context.Canceled):
		return exitError{exitInterrupted}
	case runErr != nil:
		return refusal.New(refusal.Internal, "")
	case res.TimedOut:
		rf := refusal.New(refusal.Timeout, "")
		if captured {
			rf = rf.WithPartial(res.Stdout, res.Stderr)
		}
		return rf
	}
	switch {
	case captured:
		err = writeJSON(stdout, execBody{
			OK: true, ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr,
			DurationMS: ms, Redactions: res.Redactions, Truncated: res.Truncated,
		})
	case g.JSON:
		err = writeJSON(stdout, execFinal{ExitCode: res.ExitCode, DurationMS: ms, Redactions: res.Redactions})
	}
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return exitError{res.ExitCode}
	}
	return nil
}

// sharedLayer is the layer every record lives in, or "" when they differ.
func sharedLayer(recs []vault.Entry) string {
	layer := ""
	for i, e := range recs {
		k := auditLayer(e.Layer)
		if i > 0 && k != layer {
			return ""
		}
		layer = k
	}
	return layer
}

// vaultNames lists every secret name in the vault: all of them are removed
// from the child's inherited environment (R-EXEC-01).
func (g *globals) vaultNames(s *session) ([]string, error) {
	all, err := s.v.ListAll()
	if err != nil {
		return nil, mapErr(err, "")
	}
	defer wipeEntries(all)
	seen := map[string]bool{}
	var names []string
	for _, e := range all {
		if !seen[e.Name] {
			seen[e.Name] = true
			names = append(names, e.Name)
		}
	}
	return names, nil
}

func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// pwshSingleQuotes doubles every character PowerShell reads as a single quote
// (the ASCII one and U+2018 U+2019 U+201A U+201B), so a word cannot close its
// own quoting.
var pwshSingleQuotes = strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛")

// joinCommand builds the one command string the shell runs from the words
// after --. A single word is the command as is. With several, a word that
// holds a blank (or is empty) is quoted for the shell so it stays one word:
// `sh -c 'printf "%s" x'` reaches the shell with its script in one piece.
// Words without blanks stay verbatim, so `|`, `&&`, `>f` and `$NAME` keep
// working as shell syntax.
func joinCommand(words []string, shell runner.Shell) string {
	if len(words) == 1 {
		return words[0]
	}
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = w
		if w != "" && !strings.ContainsAny(w, " \t\r\n") {
			continue
		}
		switch shell {
		case runner.ShellCmd:
			// cmd has no escape that survives /s /c for an inner quote.
			if !strings.Contains(w, `"`) {
				out[i] = `"` + w + `"`
			}
		case runner.ShellPwsh:
			out[i] = "'" + pwshSingleQuotes.Replace(w) + "'"
		default:
			out[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
	}
	return strings.Join(out, " ")
}

// startupEnv are the environment names that change how a child starts: the
// loader, the shell and interpreter startup files and options, and the
// lookup path of programs. A secret there would steer the child, not feed it.
var startupEnv = map[string]bool{
	"LD_PRELOAD": true, "LD_LIBRARY_PATH": true, "LD_AUDIT": true, "BASH_ENV": true, "ENV": true,
	"PATH": true, "PATHEXT": true, "PYTHONSTARTUP": true, "NODE_OPTIONS": true, "PERL5OPT": true,
	"RUBYOPT": true, "COMSPEC": true, "PROMPT_COMMAND": true,
	// Tool and shell configuration that steers a child (audit A4).
	"GIT_SSH_COMMAND": true, "GIT_SSH": true, "GIT_EXEC_PATH": true,
	"GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_SYSTEM": true,
	"SHELLOPTS": true, "BASHOPTS": true, "IFS": true, "CDPATH": true,
	"PYTHONPATH": true, "PYTHONHOME": true, "NODE_PATH": true,
	"PERL5LIB": true, "RUBYLIB": true,
	"JAVA_TOOL_OPTIONS": true, "_JAVA_OPTIONS": true, "GCONV_PATH": true,
	// The dynamic loader's variables, by name: the LD_ prefix as a whole is
	// not refused, because names like LD_TOKEN are legitimate.
	"LD_BIND_NOW": true, "LD_BIND_NOT": true, "LD_DEBUG": true, "LD_DEBUG_OUTPUT": true,
	"LD_PROFILE": true, "LD_PROFILE_OUTPUT": true, "LD_ORIGIN_PATH": true,
	"LD_ASSUME_KERNEL": true, "LD_DYNAMIC_WEAK": true, "LD_HWCAP_MASK": true,
	"LD_SHOW_AUXV": true, "LD_USE_LOAD_BIAS": true, "LD_POINTER_GUARD": true,
	"LD_ELF_HWCAP_MASK": true,
}

// startupEnvPrefixes are whole families of such names: macOS's loader
// variables (DYLD_) and exported bash functions (BASH_FUNC_). The Linux
// loader's LD_ variables are not a prefix here; startupEnv lists them one by one.
var startupEnvPrefixes = []string{"DYLD_", "BASH_FUNC_"}

// checkStartupEnv refuses an environment name that changes how a child starts
// (A-F10). The name is a validated variable name, never a value.
func checkStartupEnv(name string) error {
	up := strings.ToUpper(name)
	refused := startupEnv[up]
	for _, p := range startupEnvPrefixes {
		refused = refused || strings.HasPrefix(up, p)
	}
	if refused {
		return usageError{name + " cannot be used as a secret or variable name: it changes how a command starts"}
	}
	return nil
}
