package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// The store is files under the data directory (REMOTE_SYNC.md § 10): every
// write is atomic (temp file, fsync, rename), owner-only, and serialized per
// account by the server. One server instance per data directory.

const keepVersions = 10

type deviceRec struct {
	SignPub     string `json:"sign_pub"`
	BoxPub      string `json:"box_pub"`
	CreatedAt   string `json:"created_at"`
	LastSeen    string `json:"last_seen,omitempty"`
	KeyEnvelope string `json:"key_envelope,omitempty"`
	Generation  int    `json:"generation"`
}

type recoveryRec struct {
	LookupID string `json:"lookup_id"`
	AuthHash string `json:"auth_hash"`
	Envelope string `json:"envelope"`
}

type account struct {
	ID         string               `json:"id"`
	CreatedAt  string               `json:"created_at"`
	Version    int64                `json:"version"`
	Generation int                  `json:"generation"`
	Recovery   recoveryRec          `json:"recovery"`
	Devices    map[string]deviceRec `json:"devices"`
}

type store struct {
	dir string
	// devMu makes "is this device id free" and "index it" one step, so two
	// requests carrying one device id (under different account locks) cannot
	// both pass the check.
	devMu sync.Mutex
	// pendingDev holds device ids claimed by a request that has not saved its
	// account yet, so a concurrent claim does not mistake them for stale.
	pendingDev map[string]bool
}

// saveAccountFile is the account-record write primitive; tests replace it to
// inject the "version file durable, account save failed" fault (the seam
// mirrors filemerge.renameFile). Production behaviour is plain writeJSON.
var saveAccountFile = func(s *store, a *account) error {
	return writeJSON(s.path("accounts", a.ID, "account.json"), a)
}

func (s *store) path(parts ...string) string {
	return filepath.Join(append([]string{s.dir}, parts...)...)
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var r [4]byte
	_, _ = rand.Read(r[:])
	tmp := path + ".tmp." + hex.EncodeToString(r[:])
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if runtime.GOOS != "windows" {
		if d, derr := os.Open(filepath.Dir(path)); derr == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (s *store) loadAccount(id string) (*account, error) {
	var a account
	if err := readJSON(s.path("accounts", id, "account.json"), &a); err != nil {
		return nil, err
	}
	if a.Devices == nil {
		a.Devices = map[string]deviceRec{}
	}
	return &a, nil
}

func (s *store) saveAccount(a *account) error {
	return saveAccountFile(s, a)
}

// reconcileAccount aligns the account record with the version files on disk
// after a crash between putVersion and saveAccount: when the record's version
// lags behind exactly one next-version file, that file is the durable result
// of a request whose answer was lost, so the record catches up to it. It
// never moves the record backwards and never invents a version the client did
// not label (the blob's AAD must name the account, this exact version and the
// account's current generation — a rekey blob labels generation+1, so a
// crashed rekey's file is left for its retry to overwrite rather than
// advancing the version under the old generation). Returns whether the
// record was advanced.
func (s *store) reconcileAccount(a *account) (bool, error) {
	return s.reconcileAccountWithBlob(a, "")
}

// reconcileAccountWithBlob is reconcileAccount for the retry path: when
// wantBlob is non-empty the durable file must hold that exact blob, so only
// the same request's idempotent retry is adopted. A different blob at the same
// version is a competing write, not a retry, and the caller falls through to
// the normal compare-and-swap (which overwrites the file) instead of letting
// two different requests both report success.
func (s *store) reconcileAccountWithBlob(a *account, wantBlob string) (bool, error) {
	vs, err := s.versions(a.ID)
	if err != nil {
		return false, err
	}
	next := a.Version + 1
	for _, v := range vs {
		if v != next {
			continue
		}
		blob, err := s.getVersion(a.ID, v)
		if err != nil {
			return false, err
		}
		if wantBlob != "" && blob != wantBlob {
			continue // a competing writer's durable file; not this request's retry
		}
		acct, gen, ver, ok := blobAAD(blob)
		if !ok || acct != a.ID || gen != a.Generation || ver != v {
			continue // an unlabelled/rekey/orphan file is left for the retry to overwrite
		}
		a.Version = v
		return true, s.saveAccount(a)
	}
	return false, nil
}

func (s *store) accountOfDevice(device string) (string, error) {
	b, err := os.ReadFile(s.path("devices", device))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// claimDevice indexes device under accountID when no account holds it yet;
// false means it is taken (or the index cannot be written). An index entry
// whose account record does not exist (a crash between claim and save) is
// free and is taken over, unless a request in this process still holds it.
// The caller ends the claim: settleDevice once its account is saved, or
// unindexDevice when a step before the save fails.
func (s *store) claimDevice(device, accountID string) bool {
	s.devMu.Lock()
	defer s.devMu.Unlock()
	if s.pendingDev[device] {
		return false
	}
	if holder, err := s.accountOfDevice(device); err == nil && holder != "" {
		if _, serr := os.Stat(s.path("accounts", holder, "account.json")); serr == nil {
			return false
		}
	}
	if s.indexDevice(device, accountID) != nil {
		return false
	}
	if s.pendingDev == nil {
		s.pendingDev = map[string]bool{}
	}
	s.pendingDev[device] = true
	return true
}

// settleDevice ends a claim whose account was saved: the index entry stays.
func (s *store) settleDevice(device string) {
	s.devMu.Lock()
	delete(s.pendingDev, device)
	s.devMu.Unlock()
}

func (s *store) indexDevice(device, accountID string) error {
	return writeFile(s.path("devices", device), []byte(accountID))
}

func (s *store) unindexDevice(device string) {
	_ = os.Remove(s.path("devices", device))
	s.settleDevice(device)
}

// markRevoked remembers that a device was revoked, by the hash of its id,
// so its next login is told so (device_revoked) instead of "unknown".
func (s *store) markRevoked(device string) error {
	return writeFile(s.path("revoked", hash(device)), []byte("1"))
}

func (s *store) isRevoked(device string) bool {
	_, err := os.Stat(s.path("revoked", hash(device)))
	return err == nil
}

// putVersion writes one version file; it overwrites a file of the same
// version. When saveAccount fails after putVersion, that file stays orphaned
// (the account still points at the older version) and the client's retry,
// which targets the same version number, overwrites it.
func (s *store) putVersion(id string, version int64, blob string) error {
	if err := writeFile(s.path("accounts", id, "vault", fmt.Sprintf("%020d.json", version)), []byte(blob)); err != nil {
		return err
	}
	vs, err := s.versions(id)
	if err != nil {
		return err
	}
	for len(vs) > keepVersions {
		_ = os.Remove(s.path("accounts", id, "vault", fmt.Sprintf("%020d.json", vs[len(vs)-1])))
		vs = vs[:len(vs)-1]
	}
	return nil
}

// versions lists the stored versions, newest first.
func (s *store) versions(id string) ([]int64, error) {
	entries, err := os.ReadDir(s.path("accounts", id, "vault"))
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if v, err := strconv.ParseInt(name, 10, 64); err == nil {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	return out, nil
}

func (s *store) getVersion(id string, version int64) (string, error) {
	b, err := os.ReadFile(s.path("accounts", id, "vault", fmt.Sprintf("%020d.json", version)))
	return string(b), err
}
