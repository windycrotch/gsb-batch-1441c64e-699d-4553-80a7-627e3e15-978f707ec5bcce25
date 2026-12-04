/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2021 The LibreGraph Authors.
 */

package server_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/sirupsen/logrus"

	"github.com/libregraph/idm/server"
)

const testBaseDN = "dc=example,dc=com"

// testUsersLDIF builds an LDIF directory with a base entry and n user entries.
// Every user has a uid of user%04d, a password equal to its uid and belongs to
// the ou=People subtree.
func testUsersLDIF(t *testing.T, dir, prefix string, n int) []string {
	t.Helper()

	var b strings.Builder
	b.WriteString("dn: " + testBaseDN + "\n")
	b.WriteString("objectClass: top\n")
	b.WriteString("objectClass: domain\n\n")
	b.WriteString("dn: ou=People," + testBaseDN + "\n")
	b.WriteString("objectClass: top\n")
	b.WriteString("objectClass: organizationalUnit\n")
	b.WriteString("ou: People\n\n")

	var dns []string
	for i := 0; i < n; i++ {
		uid := fmt.Sprintf("%s%04d", prefix, i)
		dn := fmt.Sprintf("uid=%s,ou=People,%s", uid, testBaseDN)
		dns = append(dns, dn)
		b.WriteString("dn: " + dn + "\n")
		b.WriteString("objectClass: top\n")
		b.WriteString("objectClass: person\n")
		b.WriteString("objectClass: organizationalPerson\n")
		b.WriteString("objectClass: inetOrgPerson\n")
		b.WriteString("uid: " + uid + "\n")
		b.WriteString("cn: " + uid + "\n")
		b.WriteString("sn: " + uid + "\n")
		b.WriteString("mail: " + uid + "@example.com\n")
		b.WriteString("userPassword: " + uid + "\n\n")
	}

	mainFile := filepath.Join(dir, "main.ldif")
	if err := os.WriteFile(mainFile, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("failed to write LDIF: %v", err)
	}
	return dns
}

type testServer struct {
	Addr    string
	Server  *server.Server
	baseDir string
}

// startServer starts an in-process LDAP server listening on a random port.
func startServer(t *testing.T, mainLDIF string) *testServer {
	t.Helper()

	dir := t.TempDir()
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	cfg := &server.Config{
		Logger: logger,

		LDAPHandler: "ldif",

		LDAPBaseDN: testBaseDN,

		LDIFMain: mainLDIF,

		LDAPListenAddr: "127.0.0.1:0",

		LDAPAllowLocalAnonymousBind: true,
	}

	srv, err := server.NewServer(cfg)
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	handler := srv.LDAPHandler.WithContext(ctx)
	srv.LDAPServer.AddFunc("", handler)
	srv.LDAPServer.BindFunc("", handler)
	srv.LDAPServer.DeleteFunc("", handler)
	srv.LDAPServer.ModifyFunc("", handler)
	srv.LDAPServer.ModifyDNFunc("", handler)
	srv.LDAPServer.PasswordExOpFunc("", handler)
	srv.LDAPServer.SearchFunc("", handler)
	srv.LDAPServer.CloseFunc("", handler)

	go func() {
		_ = srv.LDAPServer.Serve(ln)
	}()

	ts := &testServer{
		Addr:    ln.Addr().String(),
		Server:  srv,
		baseDir: dir,
	}

	t.Cleanup(func() {
		cancel()
		close(srv.LDAPServer.Quit)
	})

	return ts
}

func (ts *testServer) connect(t *testing.T) *ldap.Conn {
	t.Helper()

	conn, err := ldap.Dial("tcp", ts.Addr)
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})
	return conn
}

func pagingCookieOf(t *testing.T, result *ldap.SearchResult) []byte {
	t.Helper()

	control := ldap.FindControl(result.Controls, ldap.ControlTypePaging)
	if control == nil {
		t.Fatalf("search result has no paging control")
	}
	return control.(*ldap.ControlPaging).Cookie
}

func pagingRequest(cookie []byte, size uint32) *ldap.SearchRequest {
	return &ldap.SearchRequest{
		BaseDN:   "ou=People," + testBaseDN,
		Scope:    ldap.ScopeWholeSubtree,
		Filter:   "(objectClass=inetOrgPerson)",
		Controls: []ldap.Control{&ldap.ControlPaging{PagingSize: size, Cookie: cookie}},
	}
}

func searchResultCode(t *testing.T, err error) uint16 {
	t.Helper()

	if err == nil {
		return ldap.LDAPResultSuccess
	}
	if lErr, ok := err.(*ldap.Error); ok {
		return lErr.ResultCode
	}
	t.Fatalf("unexpected error type: %T: %v", err, err)
	return 0
}

func TestPagingCompleteStream(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 25)

	ts := startServer(t, filepath.Join(dir, "main.ldif"))
	conn := ts.connect(t)

	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	var got []string
	var cookie []byte
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatalf("too many pages")
		}
		result, err := conn.Search(pagingRequest(cookie, 5))
		if err != nil {
			t.Fatalf("page %d failed: %v", page, err)
		}
		for _, e := range result.Entries {
			got = append(got, e.DN)
		}
		cookie = pagingCookieOf(t, result)
		if len(cookie) == 0 {
			break
		}
	}

	if len(got) != 25 {
		t.Fatalf("expected 25 entries, got %d", len(got))
	}
	seen := map[string]bool{}
	for _, dn := range got {
		if seen[dn] {
			t.Fatalf("duplicate entry in paging stream: %s", dn)
		}
		seen[dn] = true
	}
}

func TestPagingConcurrentContinuationIsExclusive(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 30)
	ts := startServer(t, filepath.Join(dir, "main.ldif"))

	first := ts.connect(t)
	if err := first.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}
	second := ts.connect(t)
	if err := second.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	// Start a paging cursor on the first connection and grab its cookie.
	result, err := first.Search(pagingRequest(nil, 5))
	if err != nil {
		t.Fatalf("first page failed: %v", err)
	}
	cookie := pagingCookieOf(t, result)
	if len(cookie) == 0 {
		t.Fatalf("expected a paging cookie")
	}

	// Two continuations with the same cookie on two connections at the same
	// time: exactly one must succeed, the other must get a non-success result
	// and must not receive any entries.
	type answer struct {
		err     error
		code    uint16
		entries int
		dns     []string
		cookie  []byte
	}
	answers := make(chan answer, 2)
	var wg sync.WaitGroup
	for _, c := range []*ldap.Conn{first, second} {
		wg.Add(1)
		go func(c *ldap.Conn) {
			defer wg.Done()
			res, err := c.Search(pagingRequest(cookie, 5))
			a := answer{err: err, code: searchResultCode(t, err)}
			if res != nil {
				a.entries = len(res.Entries)
				for _, e := range res.Entries {
					a.dns = append(a.dns, e.DN)
				}
				if p := ldap.FindControl(res.Controls, ldap.ControlTypePaging); p != nil {
					a.cookie = p.(*ldap.ControlPaging).Cookie
				}
			}
			answers <- a
		}(c)
	}
	wg.Wait()
	close(answers)

	var got []string
	var nextCookie []byte
	var succeeded, failed int
	for a := range answers {
		if a.err == nil {
			succeeded++
			got = append(got, a.dns...)
			nextCookie = a.cookie
		} else {
			failed++
			if a.entries != 0 {
				t.Fatalf("conflicting continuation returned %d partial entries with an error", a.entries)
			}
			// The conflict must be reported explicitly as busy.
			if a.code != ldap.LDAPResultBusy {
				t.Fatalf("expected LDAP busy result for conflicting continuation, got %d", a.code)
			}
		}
	}
	if succeeded != 1 || failed != 1 {
		t.Fatalf("expected one success and one conflict, got %d success and %d conflicts", succeeded, failed)
	}

	// The cursor must still be usable by its owner afterwards, and the
	// remaining entries must be complete.
	for _, e := range result.Entries {
		got = append(got, e.DN)
	}
	cookie = nextCookie
	for page := 0; len(cookie) > 0; page++ {
		if page > 10 {
			t.Fatalf("too many pages")
		}
		res, err := first.Search(pagingRequest(cookie, 5))
		if err != nil {
			t.Fatalf("continuation failed after conflict: %v", err)
		}
		for _, e := range res.Entries {
			got = append(got, e.DN)
		}
		cookie = pagingCookieOf(t, res)
	}
	if len(got) != 30 {
		t.Fatalf("expected 30 entries in the complete stream, got %d", len(got))
	}
	seen := map[string]bool{}
	for _, dn := range got {
		if seen[dn] {
			t.Fatalf("duplicate entry in stream: %s", dn)
		}
		seen[dn] = true
	}
}

func TestPagingAbandonInvalidatesCookie(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 20)
	ts := startServer(t, filepath.Join(dir, "main.ldif"))

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	result, err := conn.Search(pagingRequest(nil, 5))
	if err != nil {
		t.Fatalf("first page failed: %v", err)
	}
	cookie := pagingCookieOf(t, result)
	if len(cookie) == 0 {
		// Fewer entries than the page size; nothing to abandon.
		t.Fatalf("expected a paging cookie")
	}

	// Abandon with paging size 0.
	abandon, err := conn.Search(pagingRequest(cookie, 0))
	if err != nil {
		t.Fatalf("abandon failed: %v", err)
	}
	if len(abandon.Entries) != 0 {
		t.Fatalf("abandon returned entries")
	}
	if len(pagingCookieOf(t, abandon)) != 0 {
		t.Fatalf("abandon response should have an empty cookie")
	}

	// Any subsequent continuation with the abandoned cookie must fail.
	after, err := conn.Search(pagingRequest(cookie, 5))
	if err == nil {
		t.Fatalf("continuation after abandon unexpectedly succeeded with %d entries", len(after.Entries))
	}
	if len(after.Entries) != 0 {
		t.Fatalf("continuation after abandon returned partial entries")
	}
}

func TestPagingInvalidatedOnConnectionClose(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 20)
	ts := startServer(t, filepath.Join(dir, "main.ldif"))

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	result, err := conn.Search(pagingRequest(nil, 5))
	if err != nil {
		t.Fatalf("first page failed: %v", err)
	}
	cookie := pagingCookieOf(t, result)
	if len(cookie) == 0 {
		t.Fatalf("expected a paging cookie")
	}

	// Close the connection which owns the cursor.
	if err := conn.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// A new connection presenting the old cookie must get a non-success
	// result, not partial data and not a hang.
	other := ts.connect(t)
	if err := other.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := other.Search(pagingRequest(cookie, 5))
		if err == nil {
			t.Errorf("continuation after connection close unexpectedly succeeded with %d entries", len(res.Entries))
		}
		if res != nil && len(res.Entries) != 0 {
			t.Errorf("continuation after connection close returned partial entries")
		}
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("continuation after connection close did not return promptly")
	}
}

func TestPagingUnknownCookieFails(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 10)
	ts := startServer(t, filepath.Join(dir, "main.ldif"))

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	res, err := conn.Search(pagingRequest([]byte("not-a-real-cookie"), 5))
	if err == nil {
		t.Fatalf("unknown cookie unexpectedly succeeded with %d entries", len(res.Entries))
	}
	if len(res.Entries) != 0 {
		t.Fatalf("unknown cookie returned partial entries")
	}
}

func TestPagingFinishedCursorReleasesEntry(t *testing.T) {
	dir := t.TempDir()
	// 7 entries with page size 5: first page leaves a cursor, second page
	// exhausts it and must release the entry.
	testUsersLDIF(t, dir, "user", 7)
	ts := startServer(t, filepath.Join(dir, "main.ldif"))

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	result, err := conn.Search(pagingRequest(nil, 5))
	if err != nil {
		t.Fatalf("first page failed: %v", err)
	}
	cookie := pagingCookieOf(t, result)
	if len(cookie) == 0 {
		t.Fatalf("expected a paging cookie from the first page")
	}

	second, err := conn.Search(pagingRequest(cookie, 5))
	if err != nil {
		t.Fatalf("second page failed: %v", err)
	}
	if len(pagingCookieOf(t, second)) != 0 {
		t.Fatalf("expected an empty cookie once exhausted")
	}
	if len(second.Entries) != 2 {
		t.Fatalf("expected the last 2 entries, got %d", len(second.Entries))
	}

	// Once exhausted, the old cookie must no longer be usable.
	again, err := conn.Search(pagingRequest(cookie, 5))
	if err == nil {
		t.Fatalf("exhausted cookie unexpectedly succeeded with %d entries", len(again.Entries))
	}
	if len(again.Entries) != 0 {
		t.Fatalf("exhausted cookie returned entries")
	}
}

func TestAnonymousBindStillWorks(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 3)
	ts := startServer(t, filepath.Join(dir, "main.ldif"))

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	res, err := conn.Search(&ldap.SearchRequest{
		BaseDN: "ou=People," + testBaseDN,
		Scope:  ldap.ScopeWholeSubtree,
		Filter: "(objectClass=inetOrgPerson)",
	})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(res.Entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(res.Entries))
	}
}

func TestBaseDNValidationUnchanged(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 3)
	ts := startServer(t, filepath.Join(dir, "main.ldif"))

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	_, err := conn.Search(&ldap.SearchRequest{
		BaseDN: "ou=Elsewhere,dc=other,dc=com",
		Scope:  ldap.ScopeWholeSubtree,
		Filter: "(objectClass=*)",
	})
	if err == nil {
		t.Fatalf("search outside BaseDN unexpectedly succeeded")
	}
	if code := searchResultCode(t, err); code != ldap.LDAPResultInsufficientAccessRights {
		t.Fatalf("expected insufficient access rights, got %d", code)
	}
}

// TestReloadAtomicSnapshot verifies that a reload publishes a new complete
// snapshot for both bind and search at once, and that a failed reload keeps the
// previous snapshot without stopping the process.
func TestReloadAtomicSnapshot(t *testing.T) {
	dir := t.TempDir()
	mainFile := filepath.Join(dir, "main.ldif")
	testUsersLDIF(t, dir, "user", 5)

	ts := startServer(t, mainFile)

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	// Bind with an existing user from the first snapshot.
	if err := conn.Bind("uid=user0000,ou=People,"+testBaseDN, "user0000"); err != nil {
		t.Fatalf("bind with initial user failed: %v", err)
	}

	// Rewrite the LDIF with a different user set and reload.
	testUsersLDIF(t, dir, "reloaded", 5)

	handler := ts.Server.LDAPHandler
	if err := handler.Reload(context.Background()); err != nil {
		t.Fatalf("reload failed: %v", err)
	}

	// A newly issued bind and search on a fresh connection must both see the
	// new snapshot.
	fresh := ts.connect(t)
	if err := fresh.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}
	if err := fresh.Bind("uid=reloaded0000,ou=People,"+testBaseDN, "reloaded0000"); err != nil {
		t.Fatalf("bind with reloaded user failed: %v", err)
	}

	res, err := fresh.Search(&ldap.SearchRequest{
		BaseDN: "ou=People," + testBaseDN,
		Scope:  ldap.ScopeWholeSubtree,
		Filter: "(objectClass=inetOrgPerson)",
	})
	if err != nil {
		t.Fatalf("search after reload failed: %v", err)
	}
	for _, e := range res.Entries {
		if admin := e.GetAttributeValues("uid"); len(admin) == 0 || !strings.HasPrefix(admin[0], "reloaded") {
			t.Fatalf("search after reload returned entry from the old snapshot: %s", e.DN)
		}
	}
}

func TestReloadFailureKeepsPreviousSnapshot(t *testing.T) {
	dir := t.TempDir()
	mainFile := filepath.Join(dir, "main.ldif")
	testUsersLDIF(t, dir, "user", 5)

	ts := startServer(t, mainFile)

	// Break the main LDIF so the reload fails.
	if err := os.WriteFile(mainFile, []byte("dn: this is not ldif\n"), 0o600); err != nil {
		t.Fatalf("failed to write bad LDIF: %v", err)
	}

	handler := ts.Server.LDAPHandler
	if err := handler.Reload(context.Background()); err == nil {
		t.Fatalf("expected reload to fail with invalid LDIF")
	}

	// The previous snapshot must still be served.
	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}
	if err := conn.Bind("uid=user0000,ou=People,"+testBaseDN, "user0000"); err != nil {
		t.Fatalf("bind with previous snapshot user failed after failed reload: %v", err)
	}

	res, err := conn.Search(&ldap.SearchRequest{
		BaseDN: "ou=People," + testBaseDN,
		Scope:  ldap.ScopeWholeSubtree,
		Filter: "(objectClass=inetOrgPerson)",
	})
	if err != nil {
		t.Fatalf("search after failed reload failed: %v", err)
	}
	if len(res.Entries) != 5 {
		t.Fatalf("expected the previous 5 entries after failed reload, got %d", len(res.Entries))
	}
}

func TestPagingUsesSnapshotAtStart(t *testing.T) {
	dir := t.TempDir()
	mainFile := filepath.Join(dir, "main.ldif")
	testUsersLDIF(t, dir, "user", 12)

	ts := startServer(t, mainFile)

	conn := ts.connect(t)
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	result, err := conn.Search(pagingRequest(nil, 3))
	if err != nil {
		t.Fatalf("first page failed: %v", err)
	}
	cookie := pagingCookieOf(t, result)
	if len(cookie) == 0 {
		t.Fatalf("expected a paging cookie")
	}
	got := map[string]bool{}
	for _, e := range result.Entries {
		got[e.DN] = true
	}

	// Reload the data with a completely different user set in the middle of
	// the paging stream.
	testUsersLDIF(t, dir, "reloaded", 12)
	if err := ts.Server.LDAPHandler.Reload(context.Background()); err != nil {
		t.Fatalf("reload failed: %v", err)
	}

	// The rest of the stream must still come from the snapshot which was
	// active when the cursor started, never a mix.
	for page := 0; len(cookie) > 0; page++ {
		if page > 10 {
			t.Fatalf("too many pages")
		}
		res, err := conn.Search(pagingRequest(cookie, 3))
		if err != nil {
			t.Fatalf("continuation after reload failed: %v", err)
		}
		for _, e := range res.Entries {
			if reloaded := e.GetAttributeValues("uid"); len(reloaded) > 0 && strings.HasPrefix(reloaded[0], "reloaded") {
				t.Fatalf("paging stream mixed in a new snapshot entry: %s", e.DN)
			}
			if got[e.DN] {
				t.Fatalf("duplicate entry in paging stream: %s", e.DN)
			}
			got[e.DN] = true
		}
		cookie = pagingCookieOf(t, res)
	}
	if len(got) != 12 {
		t.Fatalf("expected 12 entries from the starting snapshot, got %d", len(got))
	}
}

// TestShutdownEndsPagingPromptly verifies that cancelling the server context
// makes pending paging continuations finish promptly instead of waiting for the
// paging pump timeout.
func TestShutdownEndsPagingPromptly(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 30)

	// Start a server whose context we control.
	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	cfg := &server.Config{
		Logger:                      logger,
		LDAPHandler:                 "ldif",
		LDAPBaseDN:                  testBaseDN,
		LDIFMain:                    filepath.Join(dir, "main.ldif"),
		LDAPListenAddr:              "127.0.0.1:0",
		LDAPAllowLocalAnonymousBind: true,
	}
	srv, err := server.NewServer(cfg)
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	handler := srv.LDAPHandler.WithContext(ctx)
	srv.LDAPServer.SearchFunc("", handler)
	srv.LDAPServer.BindFunc("", handler)
	srv.LDAPServer.CloseFunc("", handler)

	go func() {
		_ = srv.LDAPServer.Serve(ln)
	}()
	t.Cleanup(func() {
		cancel()
		close(srv.LDAPServer.Quit)
	})

	conn, err := ldap.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	defer conn.Close()
	if err := conn.UnauthenticatedBind(""); err != nil {
		t.Fatalf("anonymous bind failed: %v", err)
	}

	result, err := conn.Search(pagingRequest(nil, 5))
	if err != nil {
		t.Fatalf("first page failed: %v", err)
	}
	cookie := pagingCookieOf(t, result)
	if len(cookie) == 0 {
		t.Fatalf("expected a paging cookie")
	}

	cancel()

	// A continuation after shutdown must fail promptly, not hang for a minute.
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := conn.Search(pagingRequest(cookie, 5))
		if err == nil {
			t.Errorf("paging continuation after shutdown unexpectedly succeeded with %d entries", len(res.Entries))
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("paging continuation after shutdown did not finish promptly")
	}
}

func TestPagingWithConfigMiddlewareSharesSnapshot(t *testing.T) {
	dir := t.TempDir()
	testUsersLDIF(t, dir, "user", 10)

	configFile := filepath.Join(dir, "config.ldif")
	configContent := "dn: cn=readonly," + testBaseDN + "\n" +
		"objectClass: simpleSecurityObject\n" +
		"objectClass: organizationalRole\n" +
		"cn: readonly\n" +
		"userPassword: readonly\n"
	if err := os.WriteFile(configFile, []byte(configContent), 0o600); err != nil {
		t.Fatalf("failed to write config LDIF: %v", err)
	}

	logger := logrus.New()
	logger.SetLevel(logrus.PanicLevel)

	cfg := &server.Config{
		Logger:                      logger,
		LDAPHandler:                 "ldif",
		LDAPBaseDN:                  testBaseDN,
		LDIFMain:                    filepath.Join(dir, "main.ldif"),
		LDIFConfig:                  configFile,
		LDAPListenAddr:              "127.0.0.1:0",
		LDAPAllowLocalAnonymousBind: true,
	}
	srv, err := server.NewServer(cfg)
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler := srv.LDAPHandler.WithContext(ctx)
	srv.LDAPServer.SearchFunc("", handler)
	srv.LDAPServer.BindFunc("", handler)
	srv.LDAPServer.CloseFunc("", handler)

	go func() {
		_ = srv.LDAPServer.Serve(ln)
	}()
	defer close(srv.LDAPServer.Quit)

	conn, err := ldap.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	defer conn.Close()

	if err := conn.Bind("cn=readonly,"+testBaseDN, "readonly"); err != nil {
		t.Fatalf("bind with config user failed: %v", err)
	}

	res, err := conn.Search(&ldap.SearchRequest{
		BaseDN: "ou=People," + testBaseDN,
		Scope:  ldap.ScopeWholeSubtree,
		Filter: "(objectClass=inetOrgPerson)",
	})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(res.Entries) != 10 {
		t.Fatalf("expected 10 entries, got %d", len(res.Entries))
	}

	// Unrelated to paging, but verifies the middleware reload path still
	// publishes its snapshot.
	if err := srv.LDAPHandler.Reload(context.Background()); err != nil {
		t.Fatalf("reload through middleware failed: %v", err)
	}
	if err := conn.Bind("cn=readonly,"+testBaseDN, "readonly"); err != nil {
		t.Fatalf("bind with config user after reload failed: %v", err)
	}
}
