package util

import (
	"path/filepath"
	"strings"
)

// SqliteMigrateURL converts a SQLite driver DSN into the "sqlite://" URL the
// golang-migrate SQLite driver expects.
//
// Why not a plain "sqlite://" + dsn: on Windows an absolute path such as
// sqlite://C:\tmp\a.db?... is not a valid URL — url.Parse reads ":\tmp..." as a
// port and fails with `invalid port ... after host`.
//
// Why not url.URL{Path: ...}: it always prefixes the path with "/", so a bare
// file name ("gflow.db") becomes sqlite:///gflow.db and the migrate driver then
// creates the database at the filesystem root instead of the working directory
// the driver's own sql.Open would use.
//
// The string form below instead mirrors exactly what the driver opens after it
// strips its own "sqlite://" prefix:
//   - a bare or relative file name keeps no leading slash, so both the migrate
//     connection and the engine connection open the same file;
//   - an absolute Windows path (C:\...) gains one slash (sqlite:///C:/...),
//     which parses and normalises back to the same file on Windows;
//   - a Unix absolute path already starts with "/".
//
// In-memory DSNs (file::memory:?cache=shared) have no host to misparse and are
// only given the scheme.
func SqliteMigrateURL(dsn string) string {
	const scheme = "sqlite://"
	if strings.HasPrefix(dsn, scheme) {
		return dsn // already a migrate URL
	}
	pathPart, query, _ := strings.Cut(dsn, "?")
	// In-memory and other non-filesystem DSNs carry their own scheme (file:).
	if pathPart == "" || (strings.Contains(pathPart, ":") && !isDrivePath(pathPart) && !filepath.IsAbs(pathPart)) {
		return scheme + dsn
	}
	if isDrivePath(pathPart) {
		// Windows drive path (C:\...): backslashes are not URL-safe, so normalise
		// to slashes and add one leading slash to make a valid URL. The migrate
		// driver strips it again when opening the file.
		u := "/" + filepath.ToSlash(pathPart)
		if query != "" {
			u += "?" + query
		}
		return scheme + u
	}
	// Bare/relative name (rootless) or a Unix absolute path (already rooted).
	return scheme + dsn
}

// isDrivePath reports whether p starts with a Windows drive letter (C:), which
// filepath.IsAbs does not recognise unless a separator follows the colon.
func isDrivePath(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
