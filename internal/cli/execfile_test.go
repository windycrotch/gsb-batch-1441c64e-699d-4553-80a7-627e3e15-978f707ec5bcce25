package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/audit"
	"github.com/qbitdevz/qbit-vault/internal/conformance"
	"github.com/qbitdevz/qbit-vault/internal/refusal"
	"github.com/qbitdevz/qbit-vault/internal/runner"
)

// fileArgs is execArgs with --secret-file entries before the extras.
func fileArgs(session string, files []string, command string, extra ...string) []string {
	args := []string{}
	if session != "" {
		args = append(args, "--session", session)
	}
	args = append(args, "exec")
	for _, f := range files {
		args = append(args, "--secret-file", f)
	}
	args = append(args, extra...)
	return append(args, "--", command)
}

// fixtureFilesUnder lists every regular file under dir whose bytes hold a fixture.
func fixtureFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var hits []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), "TESTSECRET_") {
				hits = append(hits, filepath.Base(p))
			}
		}
		return nil
	})
	return hits
}

func TestExecSecretFileHandsAPathAndRedacts(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global")
	w.grantTo(sessA, "KUBE_CFG", "session")
	run := child(t, "leakfile", "KUBECONFIG", 0)
	code, out, errs := w.run("", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, run)...)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	noFixtures(t, "exec output", out+errs)
	if !strings.Contains(out, "raw:[REDACTED:KUBE_CFG]") || !strings.Contains(out, "done") {
		t.Fatalf("the child did not read the file or it was not redacted: %q", out)
	}
	if hits := fixtureFilesUnder(t, w.home); len(hits) != 0 {
		t.Fatalf("a fixture is left on disk: %v", hits)
	}
	if ents, _ := os.ReadDir(filepath.Join(w.home, "run")); len(ents) != 0 {
		t.Fatalf("run dir not empty: %d entries", len(ents))
	}
	var started *audit.Record
	for _, r := range w.auditEvents(audit.EventExec) {
		r := r
		if r.Outcome == "started" {
			started = &r
		}
	}
	if started == nil || started.As["KUBE_CFG"] != audit.AsFile {
		t.Fatalf("audit start record = %+v", started)
	}
	raw, _ := os.ReadFile(w.auditFile())
	noFixtures(t, "audit", string(raw))
}

func TestExecSecretFileAlongsideSecret(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global")
	w.setSecret("TOKEN_A", xg, "--global")
	w.grantTo(sessA, "KUBE_CFG", "session")
	w.grantTo(sessA, "TOKEN_A", "session")
	run := child(t, "env", "KUBECONFIG,TOKEN_A", 0)
	code, out, errs := w.run("", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, run, "--secret", "TOKEN_A")...)
	if code != 0 || !strings.Contains(out, "TOKEN_A=...0000AAA") || !strings.Contains(out, "KUBECONFIG=") || strings.Contains(out, "KUBECONFIG=<unset>") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
}

func TestExecSecretFileUsageErrors(t *testing.T) {
	many := []string{"--session", sessA, "exec"}
	for _, n := range []string{"A", "B", "C", "D", "E", "F", "G", "H", "I"} {
		many = append(many, "--secret-file", "F_"+n+"=GITHUB_TOKEN")
	}
	many = append(many, "--", "x")
	const bad = "invalid --secret-file: use ENV=NAME with valid names"
	for _, tt := range []struct {
		name string
		args []string
		msg  string
	}{
		{"lowercase", []string{"--session", sessA, "exec", "--secret-file", "kube=GITHUB_TOKEN", "--", "x"}, bad},
		{"no equals", []string{"--session", sessA, "exec", "--secret-file", "GITHUB_TOKEN", "--", "x"}, bad},
		{"two equals", []string{"--session", sessA, "exec", "--secret-file", "A=B=C", "--", "x"}, bad},
		{"empty env", []string{"--session", sessA, "exec", "--secret-file", "=GITHUB_TOKEN", "--", "x"}, bad},
		{"twice", []string{"--session", sessA, "exec", "--secret-file", "KUBECONFIG=GITHUB_TOKEN", "--secret-file", "KUBECONFIG=GITHUB_TOKEN", "--", "x"}, "duplicate environment variable in --secret-file"},
		{"also as env", []string{"--session", sessA, "exec", "--secret", "KUBECONFIG=GITHUB_TOKEN", "--secret-file", "KUBECONFIG=GITHUB_TOKEN", "--", "x"}, "duplicate environment variable in --secret-file"},
		{"startup env", []string{"--session", sessA, "exec", "--secret-file", "BASH_ENV=GITHUB_TOKEN", "--", "x"}, "BASH_ENV cannot be used as a secret or variable name: it changes how a command starts"},
		{"nine files", many, "at most 8 --secret-file flags"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newExecWorld(t)
			code, out, errs := w.run("", tt.args...)
			if code != 2 || out != "" || errs != usageErr(tt.msg) {
				t.Fatalf("code=%d out=%q err=%q", code, out, errs)
			}
		})
	}
}

// Every rule of an injected value applies to a file: the dump guard sees its
// variable name like any other.
func TestExecSecretFileDumpGuard(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global")
	w.grantTo(sessA, "KUBE_CFG", "session")
	cmds := []string{"cat $KUBECONFIG", "env", "printenv KUBECONFIG"}
	for _, c := range cmds {
		code, out, errs := w.run("", append([]string{"--json"}, fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, c)...)...)
		if code != 3 || !strings.Contains(out, `"dump_command"`) {
			t.Errorf("%q: code=%d out=%q err=%q", c, code, out, errs)
		}
	}
	code, out, _ := w.run("", append([]string{"--json"}, fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, "type %KUBECONFIG%", "--shell", "cmd")...)...)
	if code == 0 {
		t.Errorf("type %%KUBECONFIG%% ran: %q", out)
	}
}

func TestExecSecretFileNeedsAGrantAndHonoursBinaries(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global", "--binaries", "kubectl")
	w.wantRefusal(refusal.GrantRequired, "KUBE_CFG", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, "kubectl get pods")...)
	w.grantTo(sessA, "KUBE_CFG", "session")
	w.wantRefusal(refusal.ScopeBinary, "KUBE_CFG", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, "curl https://x.invalid")...)
	if ents, _ := os.ReadDir(filepath.Join(w.home, "run")); len(ents) != 0 {
		t.Fatalf("a refused command left %d run entries", len(ents))
	}
}

func TestExecSecretFileSensitiveIsOnceOnly(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global", "--sensitive")
	w.grantTo(sessA, "KUBE_CFG", "once")
	run := child(t, "leakfile", "KUBECONFIG", 0)
	if code, out, errs := w.run("", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, run)...); code != 0 {
		t.Fatalf("first run: code=%d out=%q err=%q", code, out, errs)
	}
	w.wantRefusal(refusal.GrantRequired, "KUBE_CFG", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, run)...)
}

// Never both: the file value is a secret the redactor knows in every encoding.
func TestExecSecretFileRedactsEncodings(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global")
	w.grantTo(sessA, "KUBE_CFG", "session")
	run := child(t, "leakfile", "KUBECONFIG", 0)
	_, out, errs := w.run("", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, run+" # "+xv)...)
	for _, n := range []string{xv, base64.StdEncoding.EncodeToString([]byte(xv))} {
		if strings.Contains(out+errs, n) {
			t.Fatalf("an encoding of the value reached the output")
		}
	}
}

func TestFileReadRefusedTable(t *testing.T) {
	env := []string{"KUBECONFIG"}
	for cmd, want := range map[string]bool{
		"cat $KUBECONFIG":                           true,
		"cat ${KUBECONFIG}":                         true,
		"sudo cat $KUBECONFIG":                      true,
		"/usr/bin/cat $KUBECONFIG":                  true,
		"base64 < $KUBECONFIG":                      true,
		"base64 <\"$KUBECONFIG\"":                   true,
		"echo hi | tr a-z n-za-m $KUBECONFIG":       true,
		"cp $KUBECONFIG /tmp/x":                     true,
		"ls && head -n3 $KUBECONFIG":                true,
		"sh -c 'cat $KUBECONFIG'":                   true,
		"Get-Content $env:KUBECONFIG":               true,
		"type %KUBECONFIG%":                         true,
		"kubectl get pods":                          false,
		"kubectl --kubeconfig $KUBECONFIG get pods": false,
		"ssh -i $KUBECONFIG host":                   false,
		"cat $KUBECONFIG_OTHER":                     false,
		"cat file.txt":                              false,
	} {
		if got := fileReadRefused(cmd, env, true); got != want {
			t.Errorf("%q: got %v want %v", cmd, got, want)
		}
	}
	if fileReadRefused("cat $KUBECONFIG", nil, false) {
		t.Error("with no file variable nothing is refused")
	}
}

func fileSecretArgs(extra map[string]any) map[string]any {
	a := map[string]any{"command": "x", "secrets": []any{map[string]any{"name": "KUBECONFIG", "from": "A", "as": "file"}}}
	for k, v := range extra {
		a[k] = v
	}
	return a
}

// secret_exec over the broker with as:file: conformant request and response,
// a reading command refused, wrong values and too many files refused.
func TestBrokerExecSecretFilesConform(t *testing.T) {
	sch, err := conformance.Load(filepath.Join("..", "..", "contracts", "secrets-broker", "v1", "secrets-broker.v1.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld(t)
	w.mustRun("TESTSECRET_conf_file\n", "set", "A", "--stdin")
	withBackend(t, answers(yes()))
	w.mustRun("", "--session", brokerSession, "grant", "A", "--scope", "session")
	exe := child(t, "leakfile", "KUBECONFIG", 0)
	nine := ""
	for i := 0; i < 9; i++ {
		nine += `,{"name":"F_` + string(rune('A'+i)) + `","from":"A","as":"file"}`
	}
	steps := []struct {
		name, extra, want string
		conformant        bool
	}{
		{"as file", `"command":` + jsonString(exe) + `,"secrets":[{"name":"KUBECONFIG","from":"A","as":"file"}]`, "", true},
		{"as env", `"command":` + jsonString(exe) + `,"secrets":[{"name":"KUBECONFIG","from":"A","as":"env"}]`, "", true},
		{"cat the file", `"command":"cat $KUBECONFIG","secrets":[{"name":"KUBECONFIG","from":"A","as":"file"}]`, "dump_command", true},
		{"bad as", `"command":"x","secrets":[{"name":"KUBECONFIG","from":"A","as":"pipe"}]`, "internal", false},
		{"nine files", `"command":"x","secrets":[` + nine[1:] + `]`, "internal", true},
		{"same env twice", `"command":"x","secrets":[{"name":"KUBECONFIG","from":"A","as":"file"},{"name":"KUBECONFIG","from":"A"}]`, "internal", true},
	}
	for _, s := range steps {
		req := envelope("exec", w.outside, s.extra)
		if err := sch.Request("exec", []byte(req)); (err == nil) != s.conformant {
			t.Errorf("%s: schema verdict on the request: %v (want valid=%v)", s.name, err, s.conformant)
		}
		_, out, errs := w.run(req, "broker", "--op", "exec")
		noFixtures(t, s.name, out+errs)
		def, err := sch.Response("exec", []byte(out))
		if err != nil {
			t.Errorf("%s: %v\n%s", s.name, err, out)
			continue
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(out), &m)
		got := ""
		if def == "refusal" {
			got = m["refusal"].(map[string]any)["type"].(string)
		}
		if got != s.want {
			t.Errorf("%s: got %q want %q: %s", s.name, got, s.want, out)
		}
		if s.name == "as file" && !strings.Contains(out, "raw:[REDACTED:A]") {
			t.Errorf("as file: the child did not read the file or it was not redacted: %s", out)
		}
	}
}

// A job that holds a secret file: stopping it mid-run removes the file, the
// output is redacted, and nothing under the home holds the value afterwards.
func TestMCPJobSecretFileStoppedMidRun(t *testing.T) {
	w := jobWorld(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	s := w.startMCP()
	args := map[string]any{"command": child(t, "filepid-sleep", pidFile+"|KUBECONFIG", 0), "secrets": []any{map[string]any{"name": "KUBECONFIG", "from": "A", "as": "file"}}}
	m, isErr := s.call(10, "secret_exec_start", args)
	job, _ := m["job"].(string)
	if isErr || len(job) != 32 {
		t.Fatalf("start: %v", m)
	}
	pid := readPID(t, pidFile)
	if hits := fixtureFilesUnder(t, w.home); len(hits) != 1 {
		t.Fatalf("while the job runs the value should be in exactly one file, found %d", len(hits))
	}
	var seen strings.Builder
	st := s.jobStatus(11, job, 3000)
	b, _ := json.Marshal(st)
	seen.Write(b)
	stop, _ := s.call(12, "secret_exec_stop", map[string]any{"job": job})
	b, _ = json.Marshal(stop)
	seen.Write(b)
	waitGone(t, pid, "after stop")
	out, errs := s.finish()
	seen.WriteString(out + errs + w.auditText())
	noFixtures(t, "job traffic and audit", seen.String())
	if !strings.Contains(seen.String(), "[REDACTED:A]") {
		t.Error("no redaction seen")
	}
	if hits := fixtureFilesUnder(t, w.home); len(hits) != 0 {
		t.Fatalf("after the job a file under the home still holds the value: %v", hits)
	}
	if ents, _ := os.ReadDir(filepath.Join(w.home, "run")); len(ents) != 0 {
		t.Fatalf("run dir has %d leftovers", len(ents))
	}
}

func TestExecSecretFileAuditSaysBothWhenSameSecretIsEnvAndFile(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global")
	w.grantTo(sessA, "KUBE_CFG", "session")
	run := child(t, "env", "KUBECONFIG,KUBE_VAL", 0)
	code, out, errs := w.run("", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, run, "--secret", "KUBE_VAL=KUBE_CFG")...)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	for _, r := range w.auditEvents(audit.EventExec) {
		if r.Outcome == "started" {
			if got := r.As["KUBE_CFG"]; got != audit.AsEnv+","+audit.AsFile {
				t.Fatalf("as = %q, want env,file", got)
			}
			return
		}
	}
	t.Fatal("no started record")
}

func TestExecCleanupFailureWarnsAndAudits(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("KUBE_CFG", xv, "--global")
	w.grantTo(sessA, "KUBE_CFG", "session")
	old := runCommand
	runCommand = func(ctx context.Context, sp runner.Spec) (runner.Result, error) {
		res, err := old(ctx, sp)
		res.CleanupFailed = true
		return res, err
	}
	t.Cleanup(func() { runCommand = old })
	run := child(t, "leakfile", "KUBECONFIG", 0)
	code, out, errs := w.run("", fileArgs(sessA, []string{"KUBECONFIG=KUBE_CFG"}, run)...)
	if code != 0 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	if strings.Count(errs, "warning: a temporary secret file could not be removed; it is removed by the next command that opens the vault, or run 'qbit-vault doctor'") != 1 {
		t.Fatalf("stderr = %q", errs)
	}
	noFixtures(t, "exec output", out+errs)
	found := false
	for _, r := range w.auditEvents(audit.EventExec) {
		if r.Outcome == "finished" && r.CleanupFailed {
			found = true
		}
	}
	if !found {
		t.Fatal("finished record lacks cleanup_failed")
	}
}
