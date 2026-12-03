//go:build dbtest
// +build dbtest

/*
	Copyright (C) 2024 - 2025  Pagefault Games

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU Affero General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU Affero General Public License for more details.

	You should have received a copy of the GNU Affero General Public License
	along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

package api

import (
	"net/http"
	"os"
	"testing"

	"github.com/pagefaultgames/rogueserver/db"
)

// setupDBForTests wires the API package to the real store and skips unless a
// database is configured.
func setupDBForTests(t *testing.T) {
	t.Helper()

	RequireDSN(t)

	if err := WireDBForTests(); err != nil {
		t.Fatalf("failed to open test database: %s", err)
	}

	if err := db.CreateTestSchema(); err != nil {
		t.Fatalf("failed to create test schema: %s", err)
	}
}

// WireDBForTests points the API package at the real global store.
func WireDBForTests() error {
	if err := db.OpenForTests(os.Getenv("ROGUESERVER_TEST_DSN")); err != nil {
		return err
	}

	SavedataStore = db.Store

	return nil
}

// HandleUpdateAllForTests exposes the endpoint handler to cross-package
// integration tests.
func HandleUpdateAllForTests(w http.ResponseWriter, r *http.Request) {
	handleUpdateAll(w, r)
}

// HandleSessionForTests exposes the session handler to cross-package
// integration tests.
func HandleSessionForTests(w http.ResponseWriter, r *http.Request) {
	handleSession(w, r)
}

// RequireDSN skips the test when no database is configured.
func RequireDSN(t *testing.T) {
	t.Helper()

	if os.Getenv("ROGUESERVER_TEST_DSN") == "" {
		t.Skip("set ROGUESERVER_TEST_DSN to run database-backed tests")
	}
}
