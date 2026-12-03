package cli

import (
	"regexp"
	"strings"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/broker"
	"github.com/qbitdevz/qbit-vault/internal/dumpguard"
	"github.com/qbitdevz/qbit-vault/internal/runner"
)

// runSweepAge is how old a private run directory (<home>/run/*) must be before
// a command that opens the vault removes it: the longest job a command may
// run (the timeout_ms cap) plus a margin, so a directory of a command that is
// still running is never touched.
const runSweepAge = time.Duration(broker.MaxTimeoutMS)*time.Millisecond + 10*time.Minute

// sweepRunDirs removes the secret files a crashed command left behind. It is
// best effort: whatever goes wrong, the command that called it goes on.
func sweepRunDirs(home string) {
	defer func() { _ = recover() }()
	_, _ = runner.SweepRunDirs(home, runSweepAge, time.Now())
}

// fileReaders are programs that print, copy or transform the content of the
// file they are given. A secret file is for the tool that needs it: handing
// its path to one of these would show the value in a form the output
// redaction may not recognise (rot13, line-wrapped base64, a copy elsewhere).
const fileReaders = `cat|tac|nl|type|more|less|head|tail|strings|xxd|od|hexdump|base64|b64|cp|copy|mv|move|xcopy|ln|tee|dd|tr|cut|sort|uniq|sed|awk|gawk|grep|egrep|fgrep|rg|bat|certutil|openssl|gc|get-content|select-string|sls|copy-item|cpi|move-item|out-file|set-content|sc`

// fileWrappers are words that only run what follows them.
const fileWrappers = `sudo|command|exec|nohup|time|env|xargs|builtin|call|start`

// fileReadRefused reports whether command reads the content of a secret file
// through one of fileReaders (cat $KUBECONFIG, type %KUBECONFIG%, base64 <
// $KEY, ...). The dump guard has no pattern for a variable that holds a path,
// so this is the same rule for a file as the guard is for a value: it sees
// the variable names exactly as they are injected. foreign is cmd or pwsh,
// whose text is also split on its own separators.
func fileReadRefused(command string, fileEnvs []string, foreign bool) bool {
	if len(fileEnvs) == 0 {
		return false
	}
	alt := make([]string, len(fileEnvs))
	for i, n := range fileEnvs {
		alt[i] = regexp.QuoteMeta(n)
	}
	names := strings.Join(alt, "|")
	ref := `(?:\$\{(?:` + names + `)\}|\$(?:` + names + `)\b|%(?:` + names + `)%|\$env:(?:` + names + `)\b)`
	reader := regexp.MustCompile(`(?i)^(?:(?:` + fileWrappers + `)\s+(?:-\S+\s+)*)*(?:\S*[/\\])?(?:` + fileReaders + `)(?:\.exe)?\s+.*` + ref)
	redirect := regexp.MustCompile(`<\s*"?` + ref)
	if redirect.MatchString(command) {
		return true
	}
	var texts []string
	for _, seg := range dumpguard.Segments(command) {
		texts = append(texts, seg.Text)
	}
	if foreign {
		texts = append(texts, regexp.MustCompile(`[;&|\r\n]+`).Split(command, -1)...)
	}
	for _, t := range texts {
		if reader.MatchString(strings.TrimSpace(t)) {
			return true
		}
	}
	return false
}
