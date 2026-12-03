package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setOrigin rewrites the origin remote of the repository at root ("" drops it).
func setOrigin(t *testing.T, root, origin string) {
	t.Helper()
	cfg := "[core]\n\tbare = false\n"
	if origin != "" {
		cfg += "[remote \"origin\"]\n\turl = " + origin + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLayerPausedWhenOriginChanges(t *testing.T) {
	v, _ := newVault(t)
	root := fakeRepo(t, "https://github.com/acme/shop-api.git")
	proj := Layer{Project: true, Root: root, Label: "shop-api"}
	mustPut(t, v, Global(), "API_KEY", rec("TESTSECRET_global"))
	mustPut(t, v, Global(), "ONLY_GLOBAL", rec("TESTSECRET_only_global"))
	mustPut(t, v, proj, "API_KEY", rec("TESTSECRET_project"))

	// Same repository, another spelling of the same remote: not paused.
	setOrigin(t, root, "git@github.com:acme/shop-api.git")
	if p, err := v.Paused(root); err != nil || p {
		t.Fatalf("same origin paused=%v err=%v", p, err)
	}
	if _, l, err := v.Resolve("API_KEY", root); err != nil || !l.Project {
		t.Fatalf("resolve before change: %v %v", l, err)
	}

	for _, origin := range []string{"https://github.com/other/thing.git", ""} {
		setOrigin(t, root, origin)
		if p, err := v.Paused(root); err != nil || !p {
			t.Fatalf("origin %q: paused=%v err=%v", origin, p, err)
		}
		// A project name never falls back to the global value.
		if _, _, err := v.Resolve("API_KEY", root); !errors.Is(err, ErrPaused) {
			t.Fatalf("origin %q: resolve project name: %v", origin, err)
		}
		// A global-only name still resolves.
		if _, l, err := v.Resolve("ONLY_GLOBAL", root); err != nil || l.Project {
			t.Fatalf("origin %q: global name: %v %v", origin, l, err)
		}
		// Writes into the paused layer are refused and change nothing.
		if err := v.Put(proj, "NEW", rec("TESTSECRET_new")); !errors.Is(err, ErrPaused) {
			t.Fatalf("put: %v", err)
		}
		if err := v.Move("ONLY_GLOBAL", Global(), proj, false); !errors.Is(err, ErrPaused) {
			t.Fatalf("move in: %v", err)
		}
		if err := v.Move("API_KEY", proj, Global(), true); !errors.Is(err, ErrPaused) {
			t.Fatalf("move out: %v", err)
		}
		es, err := v.List(root)
		if err != nil {
			t.Fatal(err)
		}
		var sawPaused bool
		for _, e := range es {
			if e.Name == "NEW" {
				t.Fatal("refused put stored a record")
			}
			if e.Layer.Project {
				sawPaused = e.Paused
			}
		}
		if !sawPaused {
			t.Fatal("list does not mark the paused layer")
		}
	}

	// Removing from a paused layer narrows access and is allowed.
	if err := v.Remove(proj, "API_KEY"); err != nil {
		t.Fatalf("remove: %v", err)
	}
}

func TestLayerWithoutOriginNeverPauses(t *testing.T) {
	v, _ := newVault(t)
	root := fakeRepo(t, "")
	proj := Layer{Project: true, Root: root, Label: "shop-api"}
	mustPut(t, v, proj, "API_KEY", rec("TESTSECRET_project"))
	setOrigin(t, root, "https://github.com/acme/shop-api.git")
	if p, err := v.Paused(root); err != nil || p {
		t.Fatalf("layer without origin paused=%v err=%v", p, err)
	}
	if _, _, err := v.Resolve("API_KEY", root); err != nil {
		t.Fatal(err)
	}
}

func TestAcceptOrigin(t *testing.T) {
	v, _ := newVault(t)
	root := fakeRepo(t, "https://github.com/acme/shop-api.git")
	proj := Layer{Project: true, Root: root, Label: "shop-api"}
	mustPut(t, v, proj, "API_KEY", rec("TESTSECRET_project"))

	if _, _, err := v.AcceptOriginWithGrants(root, "github.com/acme/shop-api", nil); !errors.Is(err, ErrNotPaused) {
		t.Fatalf("accept while not paused: %v", err)
	}
	if _, _, err := v.AcceptOriginWithGrants(t.TempDir(), "", nil); !errors.Is(err, ErrNoProject) {
		t.Fatalf("accept outside a repository: %v", err)
	}
	if _, _, err := v.AcceptOriginWithGrants(fakeRepo(t, "https://x.test/a/b"), "x.test/a/b", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accept for a repository without a layer: %v", err)
	}

	setOrigin(t, root, "https://github.com/acme/shop-api-renamed.git")
	// The origin shown to the user is not the one the repository has now.
	if _, _, err := v.AcceptOriginWithGrants(root, "github.com/acme/other", nil); !errors.Is(err, ErrOriginChanged) {
		t.Fatalf("accept a stale origin: %v", err)
	}
	if p, _ := v.Paused(root); !p {
		t.Fatal("a refused accept unpaused the layer")
	}
	info, _, err := v.AcceptOriginWithGrants(root, "github.com/acme/shop-api-renamed", nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.Secrets != 1 || info.Label != "shop-api" || info.From != "github.com/acme/shop-api" || info.To != "github.com/acme/shop-api-renamed" {
		t.Fatalf("info %+v", info)
	}
	if p, _ := v.Paused(root); p {
		t.Fatal("still paused after accept")
	}
	if _, _, err := v.Resolve("API_KEY", root); err != nil {
		t.Fatal(err)
	}
}

func TestPausedInfo(t *testing.T) {
	v, _ := newVault(t)
	root := fakeRepo(t, "https://github.com/acme/shop-api.git")
	mustPut(t, v, Layer{Project: true, Root: root, Label: "shop-api"}, "API_KEY", rec("TESTSECRET_project"))
	setOrigin(t, root, "https://github.com/other/thing.git")
	info, err := v.PausedInfo(root)
	if err != nil {
		t.Fatal(err)
	}
	if info.Label != "shop-api" || info.From != "github.com/acme/shop-api" || info.To != "github.com/other/thing" || info.Secrets != 1 {
		t.Fatalf("%+v", info)
	}
}

func TestMissingRepositoryIsNotPaused(t *testing.T) {
	v, _ := newVault(t)
	root := fakeRepo(t, "https://github.com/acme/shop-api.git")
	mustPut(t, v, Layer{Project: true, Root: root, Label: "shop-api"}, "API_KEY", rec("TESTSECRET_project"))
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if p, err := v.Paused(root); err != nil || p {
		t.Fatalf("gone repository paused=%v err=%v", p, err)
	}
	es, err := v.ListAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.Paused {
			t.Fatalf("listed as paused: %+v", e.Layer)
		}
	}
}

// bodyState is every record of the vault with its identity and value, to
// compare before and after a refused write. Test only.
func bodyState(t *testing.T, v *Vault) string {
	t.Helper()
	es, err := v.ListAll()
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, e := range es {
		val := e.Record.Value.Reveal()
		sb.WriteString(strings.Join([]string{e.Layer.Key(), e.Name, e.Record.ID, string(val), e.Record.Description, e.Record.UpdatedAt, e.Record.PreviousReplacedAt}, "|") + "\n")
		clear(val)
	}
	return sb.String()
}

func TestEveryWriteIntoAPausedLayerIsRefusedAndChangesNothing(t *testing.T) {
	cases := []struct {
		name string
		do   func(v *Vault, proj Layer) error
	}{
		{"ReplaceWithGrants", func(v *Vault, proj Layer) error {
			_, err := v.ReplaceWithGrants(proj, "API_KEY", rec("TESTSECRET_new"), &fakeEditor{})
			return err
		}},
		{"EditWithGrants", func(v *Vault, proj Layer) error {
			r := rec("")
			r.Description = "changed"
			_, err := v.EditWithGrants(proj, "API_KEY", r, &fakeEditor{})
			return err
		}},
		{"RevertWithGrants", func(v *Vault, proj Layer) error {
			_, err := v.RevertWithGrants(proj, "API_KEY", &fakeEditor{})
			return err
		}},
		{"PutManyWithGrants", func(v *Vault, proj Layer) error {
			_, _, err := v.PutManyWithGrants(proj, []string{"NEW_KEY"}, map[string]Record{"NEW_KEY": rec("TESTSECRET_new")}, &fakeEditor{})
			return err
		}},
		{"PutMissing", func(v *Vault, proj Layer) error {
			return v.PutMissing(proj, []string{"NEW_KEY"}, map[string]Record{"NEW_KEY": rec("TESTSECRET_new")})
		}},
		{"ImportAll new name", func(v *Vault, proj Layer) error {
			_, _, err := v.ImportAll([]LayerRecords{{Layer: proj, Records: []NamedRecord{{Name: "NEW_KEY", Record: rec("TESTSECRET_import")}}}}, &fakeEditor{})
			return err
		}},
		{"ImportAll existing name", func(v *Vault, proj Layer) error {
			_, _, err := v.ImportAll([]LayerRecords{{Layer: proj, Records: []NamedRecord{{Name: "API_KEY", Record: rec("TESTSECRET_import")}}}}, &fakeEditor{})
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, _ := newVault(t)
			root := fakeRepo(t, "https://github.com/acme/shop-api.git")
			proj := Layer{Project: true, Root: root, Label: "shop-api"}
			mustPut(t, v, proj, "API_KEY", rec("TESTSECRET_project"))
			// A previous value, so revert has something to swap.
			if _, err := v.ReplaceWithGrants(proj, "API_KEY", rec("TESTSECRET_project_v2"), &fakeEditor{}); err != nil {
				t.Fatal(err)
			}
			setOrigin(t, root, "https://github.com/other/thing.git")
			if p, err := v.Paused(root); err != nil || !p {
				t.Fatalf("paused=%v err=%v", p, err)
			}
			before := bodyState(t, v)
			if err := c.do(v, proj); !errors.Is(err, ErrPaused) {
				t.Fatalf("err = %v, want ErrPaused", err)
			}
			if got := bodyState(t, v); got != before {
				t.Fatalf("a refused write changed the vault:\nbefore:\n%s\nafter:\n%s", before, got)
			}
		})
	}
}

func TestNestedDirectoryOfAPausedRepositoryResolvesAsPaused(t *testing.T) {
	v, _ := newVault(t)
	root := fakeRepo(t, "https://github.com/acme/shop-api.git")
	mustPut(t, v, Layer{Project: true, Root: root, Label: "shop-api"}, "API_KEY", rec("TESTSECRET_project"))
	mustPut(t, v, Global(), "API_KEY", rec("TESTSECRET_global"))
	nested := filepath.Join(root, "services", "api")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, l, err := v.Resolve("API_KEY", nested); err != nil || !l.Project {
		t.Fatalf("before the change: %v %v", l, err)
	}
	setOrigin(t, root, "https://github.com/other/thing.git")
	if _, _, err := v.Resolve("API_KEY", nested); !errors.Is(err, ErrPaused) {
		t.Fatalf("nested directory: %v, want ErrPaused", err)
	}
}
