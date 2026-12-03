package cli

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// The test binary doubles as the child process of `exec` tests: when
// QBV_CLI_CHILD is set, TestMain runs that mode instead of the tests, which
// keeps them portable (no sh utilities needed).
const (
	envChild     = "QBV_CLI_CHILD"
	envChildArg  = "QBV_CLI_ARG"
	envChildExit = "QBV_CLI_EXIT"
)

func childMain(mode string) {
	arg := os.Getenv(envChildArg)
	code, _ := strconv.Atoi(os.Getenv(envChildExit))
	switch mode {
	case "mark": // proves the command ran
		_ = os.WriteFile(arg, []byte("ran"), 0o600)
	case "leaks": // the value of env var arg in every encoding the redactor models
		v := os.Getenv(arg)
		j, _ := json.Marshal(v)
		fmt.Println("raw:" + v)
		fmt.Println("b64:" + base64.StdEncoding.EncodeToString([]byte(v)))
		fmt.Println("b64u:" + base64.URLEncoding.EncodeToString([]byte(v)))
		fmt.Println("pct:" + url.QueryEscape(v))
		fmt.Println("json:" + string(j[1:len(j)-1]))
		fmt.Fprintln(os.Stderr, "err:"+v)
		h := len(v) / 2
		os.Stdout.WriteString("split:" + v[:h])
		time.Sleep(120 * time.Millisecond)
		os.Stdout.WriteString(v[h:] + "\n")
		fmt.Println("done")
	case "leakfile": // the content of the file whose path is in env var arg, in the encodings of "leaks"
		raw, _ := os.ReadFile(os.Getenv(arg))
		v := strings.TrimSuffix(string(raw), "\n")
		j, _ := json.Marshal(v)
		fmt.Println("raw:" + v)
		fmt.Println("b64:" + base64.StdEncoding.EncodeToString([]byte(v)))
		fmt.Println("json:" + string(j[1:len(j)-1]))
		fmt.Fprintln(os.Stderr, "err:"+v)
		fmt.Println("done")
	case "filepid-sleep": // arg is pidfile|VAR: writes the pid, prints the content of the file named by env var VAR, waits a minute
		pidFile, name, _ := strings.Cut(arg, "|")
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		raw, _ := os.ReadFile(os.Getenv(name))
		fmt.Println("raw:" + strings.TrimSuffix(string(raw), "\n"))
		time.Sleep(time.Minute)
	case "utf16": // the value of env var arg as UTF-16LE (PowerShell 5.1 redirection), BOM first
		out := []byte{0xFF, 0xFE}
		for _, u := range utf16.Encode([]rune(os.Getenv(arg) + "\n")) {
			out = append(out, byte(u), byte(u>>8))
		}
		os.Stdout.Write(out)
		os.Stderr.Write(out)
	case "env": // NAME=<value tail or <unset>> for each name in arg
		for _, n := range strings.Split(arg, ",") {
			v, ok := os.LookupEnv(n)
			switch {
			case !ok:
				v = "<unset>"
			case len(v) > 7:
				v = "..." + v[len(v)-7:]
			}
			fmt.Printf("%s=%s\n", n, v)
		}
	case "args":
		fmt.Println(strings.Join(os.Args[1:], ","))
	case "partial-sleep":
		os.Stdout.WriteString("PARTIAL_OUT\n")
		time.Sleep(time.Minute)
	case "sabotage-audit": // arg is the vault home: replace the audit log by a directory
		_ = os.Remove(filepath.Join(arg, "audit.jsonl"))
		_ = os.Mkdir(filepath.Join(arg, "audit.jsonl"), 0o700)
	case "jobs-out": // a first line, a pause of arg milliseconds, a second line
		ms, _ := strconv.Atoi(arg)
		fmt.Println("first")
		time.Sleep(time.Duration(ms) * time.Millisecond)
		fmt.Println("second")
	case "pid-sleep": // writes its pid to the file arg, then waits a minute
		_ = os.WriteFile(arg, []byte(strconv.Itoa(os.Getpid())), 0o600)
		time.Sleep(time.Minute)
	case "gate": // "before", then waits for the file arg to exist, then "after"
		fmt.Println("before")
		waitForFile(arg)
		fmt.Println("after")
	case "gated-split": // arg is dir|VAR: the value of VAR in two halves, raw then base64, each half after a gate
		dir, name, _ := strings.Cut(arg, "|")
		v := os.Getenv(name)
		b := base64.StdEncoding.EncodeToString([]byte(v))
		os.Stdout.WriteString("raw:" + v[:len(v)/2])
		touch(filepath.Join(dir, "ready1"))
		waitForFile(filepath.Join(dir, "go1"))
		os.Stdout.WriteString(v[len(v)/2:] + "\n")
		os.Stderr.WriteString("b64:" + b[:len(b)/2])
		touch(filepath.Join(dir, "ready2"))
		waitForFile(filepath.Join(dir, "go2"))
		os.Stderr.WriteString(b[len(b)/2:] + "\n")
	case "cut-sleep": // all but the last byte of env var arg, then waits a minute
		v := os.Getenv(arg)
		os.Stdout.WriteString("p:" + v[:len(v)-1])
		time.Sleep(time.Minute)
	case "cat":
		buf := make([]byte, 64)
		n, _ := os.Stdin.Read(buf)
		os.Stdout.Write(buf[:n])
	}
	os.Exit(code)
}

func touch(path string) { _ = os.WriteFile(path, nil, 0o600) }

// waitForFile blocks the child until path exists (at most 30 s).
func waitForFile(path string) {
	for i := 0; i < 1500; i++ {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// child selects the child's mode for the next exec and returns the command
// that starts it: the quoted path of the test binary.
func child(t *testing.T, mode, arg string, exit int) string {
	t.Helper()
	t.Setenv(envChild, mode)
	t.Setenv(envChildArg, arg)
	t.Setenv(envChildExit, strconv.Itoa(exit))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return `"` + filepath.ToSlash(exe) + `"`
}
