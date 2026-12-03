package vault

import (
	"os"
	"testing"
)

func TestMovedMatch(t *testing.T) {
	v, _ := newVault(t)
	old := fakeRepo(t, "git@github.com:acme/shop-api.git")
	mustPut(t, v, Layer{Project: true, Root: old, Label: "shop-api"}, "K", rec("TESTSECRET_k"))
	fresh := fakeRepo(t, "https://github.com/acme/shop-api.git")

	if _, _, ok, err := v.MovedMatch(fresh); err != nil || ok {
		t.Fatalf("old folder still there: ok=%v err=%v", ok, err)
	}
	if err := os.RemoveAll(old); err != nil {
		t.Fatal(err)
	}
	label, root, ok, err := v.MovedMatch(fresh)
	if err != nil || !ok || label != "shop-api" || root != old {
		t.Fatalf("label=%q root=%q ok=%v err=%v", label, root, ok, err)
	}
	// A different origin or none never matches.
	setOrigin(t, fresh, "https://github.com/other/thing.git")
	if _, _, ok, _ := v.MovedMatch(fresh); ok {
		t.Fatal("matched another origin")
	}
	setOrigin(t, fresh, "")
	if _, _, ok, _ := v.MovedMatch(fresh); ok {
		t.Fatal("matched an empty origin")
	}
}
