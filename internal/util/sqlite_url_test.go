package util

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestSqliteMigrateURL(t *testing.T) {
	cases := []struct {
		name   string
		dsn    string
		want   string
		wantOn string // GOOS the exact expectation applies to ("" = all platforms)
	}{
		{
			name:   "windows absolute path",
			dsn:    `C:\tmp\gflow.db?_busy_timeout=10000&_pragma=journal_mode(WAL)`,
			want:   "sqlite:///C:/tmp/gflow.db?_busy_timeout=10000&_pragma=journal_mode(WAL)",
			wantOn: "windows",
		},
		{
			name:   "windows path without query",
			dsn:    `D:\data\test.db`,
			want:   "sqlite:///D:/data/test.db",
			wantOn: "windows",
		},
		{
			name: "unix absolute path",
			dsn:  "/tmp/gflow.db?_busy_timeout=10000",
			want: "sqlite:///tmp/gflow.db?_busy_timeout=10000",
		},
		{
			name: "bare file name stays rootless",
			dsn:  "gflow.db?_busy_timeout=10000&_pragma=journal_mode(WAL)",
			want: "sqlite://gflow.db?_busy_timeout=10000&_pragma=journal_mode(WAL)",
		},
		{
			name: "relative file name stays rootless",
			dsn:  "sub/gflow.db",
			want: "sqlite://sub/gflow.db",
		},
		{
			name: "in-memory shared",
			dsn:  "file::memory:?cache=shared",
			want: "sqlite://file::memory:?cache=shared",
		},
		{
			name: "already a migrate url",
			dsn:  "sqlite:///tmp/gflow.db",
			want: "sqlite:///tmp/gflow.db",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SqliteMigrateURL(tc.dsn)
			if tc.wantOn == "" || (tc.wantOn == "windows" && isWindows()) {
				if got != tc.want {
					t.Errorf("SqliteMigrateURL(%q) = %q, want %q", tc.dsn, got, tc.want)
				}
			}
			// Every produced URL must parse — the property that originally broke on
			// Windows when a bare "sqlite://" + "C:\..." DSN reached url.Parse.
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("produced URL %q does not parse: %v", got, err)
			}
			if u.Scheme != "sqlite" {
				t.Errorf("scheme = %q, want sqlite", u.Scheme)
			}
			// The migrate driver strips "sqlite://" and opens the remainder, so the
			// remainder must equal the original DSN (the exact string the engine opens).
			if tc.name != "already a migrate url" {
				if rest := strings.TrimPrefix(got, "sqlite://"); rest != tc.dsn && tc.name != "windows absolute path" && tc.name != "windows path without query" {
					t.Errorf("driver DSN after stripping the scheme = %q, want %q", rest, tc.dsn)
				}
			}
		})
	}
}

func isWindows() bool { return filepath.Separator == '\\' }
