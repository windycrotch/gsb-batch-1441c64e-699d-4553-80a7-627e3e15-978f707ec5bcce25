package vault

import (
	"errors"
	"os"
	"path/filepath"
)

// A project layer is keyed by its repository root (STORAGE.md § Layers), so
// another repository cloned later at the same path would inherit it
// (THREAT_MODEL.md R18). The layer remembers the origin remote its
// repository had when it was created; when the repository at the root now
// has a different origin, or none, the layer is paused on this device: its
// names neither resolve nor fall back to the global layer, nothing is
// written into or moved out of it, and its project grants do not apply,
// until the user accepts the new origin (AcceptOriginWithGrants) or relinks
// the layer. A layer without a stored origin is never paused: there is
// nothing to compare.

var (
	// ErrPaused means a project layer is paused because its repository
	// changed.
	ErrPaused = errors.New("project_paused")
	// ErrNotPaused means accept-origin found nothing to accept.
	ErrNotPaused = errors.New("vault: the project layer is not paused")
	// ErrOriginChanged means the repository's origin changed again between
	// the confirmation and the write.
	ErrOriginChanged = errors.New("vault: the repository's origin changed again")
)

// OriginInfo describes a project layer and the origin change of its
// repository. From is the stored origin, To the one the repository has now
// ("" when it has none).
type OriginInfo struct {
	Label   string
	Root    string
	From    string
	To      string
	Secrets int
}

// pausedRoot reports whether the project layer at root is paused.
// A root whose repository is gone from this device (moved or deleted) is not
// paused: nothing resolves there, and the way back is relink, not
// accept-origin.
func (b *body) pausedRoot(root string) bool {
	p := b.Projects[root]
	if p == nil || p.Origin == "" {
		return false
	}
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		return false
	}
	return originOf(root) != p.Origin
}

// writable refuses a write into, or a move out of, a paused layer.
func (b *body) writable(l Layer) error {
	if l.Project && b.pausedRoot(l.Root) {
		return ErrPaused
	}
	return nil
}

// Paused reports whether the project layer of the repository root is paused.
// A root without a layer is not paused.
func (v *Vault) Paused(root string) (bool, error) {
	paused := false
	err := v.read(func(b *body) error {
		paused = b.pausedRoot(root)
		return nil
	})
	return paused, err
}

// PausedInfo describes the paused layer of the repository of cwd, or returns
// ErrNotPaused when there is none.
func (v *Vault) PausedInfo(cwd string) (OriginInfo, error) {
	root, ok, err := ProjectRoot(cwd)
	if err != nil {
		return OriginInfo{}, err
	}
	if !ok {
		return OriginInfo{}, ErrNotPaused
	}
	var info OriginInfo
	err = v.read(func(b *body) error {
		if !b.pausedRoot(root) {
			return ErrNotPaused
		}
		p := b.Projects[root]
		info = OriginInfo{Label: p.Label, Root: root, From: p.Origin, To: originOf(root), Secrets: len(p.Secrets)}
		return nil
	})
	return info, err
}

// AcceptOriginWithGrants stores the current origin of the repository dir as
// the origin of its paused project layer and drops every grant of that layer,
// under one vault lock: like relink it can only narrow access, and the user
// grants again. The grants are dropped first, so a failure between the two
// writes leaves the layer paused with fewer grants, never unpaused with its
// old ones. expectTo is the origin the user was shown: when the repository
// has another one by now, nothing changes (ErrOriginChanged). dir must be
// inside a repository (ErrNoProject) with a layer here (ErrNotFound) that is
// paused (ErrNotPaused).
func (v *Vault) AcceptOriginWithGrants(dir, expectTo string, ed GrantsEditor) (OriginInfo, GrantsResult, error) {
	root, ok, err := ProjectRoot(dir)
	if err != nil {
		return OriginInfo{}, GrantsResult{}, err
	}
	if !ok {
		return OriginInfo{}, GrantsResult{}, ErrNoProject
	}
	var (
		info OriginInfo
		res  GrantsResult
	)
	check := func(b *body) error {
		p := b.Projects[root]
		if p == nil {
			return ErrNotFound
		}
		if !b.pausedRoot(root) {
			return ErrNotPaused
		}
		info = OriginInfo{Label: p.Label, Root: root, From: p.Origin, To: originOf(root), Secrets: len(p.Secrets)}
		if info.To != expectTo {
			return ErrOriginChanged
		}
		return nil
	}
	err = v.locked(true, func() error {
		b, err := v.load()
		if err != nil {
			return err
		}
		if err := check(b); err != nil {
			return err
		}
		res, err = v.editGrantsLocked(ed, func(ed GrantsEditor, body []byte) ([]byte, int, error) {
			return ed.DropLayer(body, Layer{Project: true, Root: root}.Key())
		})
		if err != nil {
			return err
		}
		return v.mutateLocked(func(b *body) error {
			if err := check(b); err != nil {
				return err
			}
			b.Projects[root].Origin = info.To
			return nil
		})
	})
	return info, res, err
}
