package testinfra

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
)

// migrationsDir resolves the auth_service/migrations directory relative to
// this source file so tests work regardless of the caller's working
// directory.
func migrationsDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("could not resolve caller for migrations directory")
	}
	// internal/testinfra -> auth_service/migrations
	root := filepath.Join(filepath.Dir(file), "..", "..", "migrations")
	return filepath.Abs(root)
}

func strconvParseUint16(s string) (uint16, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid port %q: %w", s, err)
	}
	return uint16(n), nil
}
