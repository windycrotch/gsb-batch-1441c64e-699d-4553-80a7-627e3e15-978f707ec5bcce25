package server

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/hectorm/cardea/pkg/authkeys"
)

type authKeysDB map[string][]*authkeys.AuthorizedKeyOptions

// readAuthorizedKeysFile reads and parses the authorized keys file. Unlike
// newAuthorizedKeysDB it does not log parse warnings and it returns them to the
// caller so the reload path can decide whether the rewrite is usable.
func (srv *Server) readAuthorizedKeysFile(path string) (authKeysDB, []authkeys.Warning, error) {
	path = filepath.Clean(path)

	// Create an empty file if it does not exist yet, so the watcher can watch
	// the directory and later picks up rules written by the operator.
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		_ = f.Close()
	} else if !os.IsExist(err) {
		return nil, nil, err
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}

	authKeysDB, warnings, err := authkeys.ParseFile(content)
	if err != nil {
		return nil, warnings, err
	}

	return authKeysDB, warnings, nil
}

func logAuthorizedKeysWarnings(warnings []authkeys.Warning) {
	for _, w := range warnings {
		if w.Context != "" {
			slog.Warn("authorized_keys file parse", "line", w.Line, "reason", w.Message, "context", w.Context)
		} else {
			slog.Warn("authorized_keys file parse", "line", w.Line, "reason", w.Message)
		}
	}
}

func (srv *Server) newAuthorizedKeysDB(path string) (authKeysDB, error) {
	authKeysDB, warnings, err := srv.readAuthorizedKeysFile(path)
	logAuthorizedKeysWarnings(warnings)
	return authKeysDB, err
}
