package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/exitcode"
)

// A4 (audit-2026-12): names that change how a child starts, beyond the
// original set in startenv_test.go.
var moreStartupEnvNames = []string{
	"GIT_SSH_COMMAND", "GIT_SSH", "GIT_EXEC_PATH", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
	"SHELLOPTS", "BASHOPTS", "IFS", "CDPATH", "PYTHONPATH", "PYTHONHOME", "NODE_PATH",
	"PERL5LIB", "RUBYLIB", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "GCONV_PATH",
	"LD_DEBUG", "LD_BIND_NOW", "BASH_FUNC_X",
}

// loaderEnvNames are the dynamic-loader variables refused by name; the LD_
// prefix as a whole is not refused (LD_TOKEN is a legitimate name).
var loaderEnvNames = []string{
	"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "LD_BIND_NOW", "LD_BIND_NOT", "LD_DEBUG",
	"LD_DEBUG_OUTPUT", "LD_PROFILE", "LD_PROFILE_OUTPUT", "LD_ORIGIN_PATH", "LD_ASSUME_KERNEL",
	"LD_DYNAMIC_WEAK", "LD_HWCAP_MASK", "LD_SHOW_AUXV", "LD_USE_LOAD_BIAS", "LD_POINTER_GUARD",
	"LD_ELF_HWCAP_MASK", "ld_preload",
}

func TestCheckStartupEnvRefusesTheExtendedSet(t *testing.T) {
	for _, name := range append(moreStartupEnvNames, "bash_func_x", "BASH_FUNC_foo%%") {
		if err := checkStartupEnv(name); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	for _, name := range loaderEnvNames {
		if err := checkStartupEnv(name); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	for _, ok := range []string{"LD_TOKEN", "LD_API_KEY", "GIT_TOKEN", "IFS_TOKEN", "MY_PYTHONPATH", "LDAP_URL", "BASH_VERSION_X", "NODE_PATHS"} {
		if err := checkStartupEnv(ok); err != nil {
			t.Errorf("%s must be allowed: %v", ok, err)
		}
	}
}

func TestExecRefusesTheExtendedStartupNames(t *testing.T) {
	w := newExecWorld(t)
	w.setSecret("GITHUB_TOKEN", xv, "--global")
	w.grantTo(sessA, "GITHUB_TOKEN", "session")
	mk := marker(t)
	run := child(t, "mark", mk, 0)
	for _, name := range moreStartupEnvNames {
		for _, flag := range []string{"--secret", "--secret-file"} {
			args := []string{"--session", sessA, "exec", flag, name + "=GITHUB_TOKEN", "--", run}
			code, out, errs := w.run("", args...)
			// _JAVA_OPTIONS is not a valid variable name for the CLI at all:
			// it is refused earlier, as a usage error, with the generic text.
			if code != exitcode.Usage || out != "" || (name != "_JAVA_OPTIONS" && errs != usageErr(startupMsg(name))) {
				t.Errorf("%s %s: code=%d stdout=%q stderr=%q", flag, name, code, out, errs)
			}
			if strings.Contains(out+errs, "TESTSECRET_") {
				t.Errorf("%s %s: a value reached the output", flag, name)
			}
		}
	}
	if ran(mk) {
		t.Fatal("a refused exec started the child")
	}
}

func TestBrokerExecRefusesTheExtendedStartupNames(t *testing.T) {
	w := newWorld(t)
	w.mustRun("TESTSECRET_bk_startup\n", "set", "A", "--stdin")
	withBackend(t, answers(yes()))
	w.mustRun("", "--session", brokerSession, "grant", "A", "--scope", "session")
	mk := marker(t)
	exe := child(t, "mark", mk, 0)
	for _, name := range append([]string{"BASH_ENV"}, moreStartupEnvNames...) {
		for _, as := range []string{"env", "file"} {
			req := envelope("exec", w.outside, `"command":`+jsonString(exe)+`,"secrets":[{"name":`+jsonString(name)+`,"from":"A","as":"`+as+`"}]`)
			_, out, errs := w.run(req, "broker", "--op", "exec")
			noFixtures(t, name, out+errs)
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Errorf("%s/%s: %v: %s", name, as, err, out)
				continue
			}
			if _, refused := m["refusal"]; !refused {
				t.Errorf("%s/%s: the broker ran the command: %s", name, as, out)
			}
		}
	}
	if ran(mk) {
		t.Fatal("a refused broker exec started the child")
	}
}
