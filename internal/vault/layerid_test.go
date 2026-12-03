package vault

import "testing"

// odd/tasks/project-identity.md L7: a listing says which layer an entry is in,
// so two unlinked layers with one label are not taken for one.
func TestEntriesCarryTheirLayerID(t *testing.T) {
	v, _ := newVault(t)
	root := fakeRepo(t, "https://github.com/acme/shop-api.git")
	proj := Layer{Project: true, Root: root, Label: "shop-api"}
	mustPut(t, v, Global(), "G", rec("TESTSECRET_g"))
	mustPut(t, v, proj, "P", rec("TESTSECRET_p"))
	for i := range 2 {
		err := v.mutate(func(b *body) error {
			b.unlinked = append(b.unlinked, &projectBody{Label: "twin", Origin: "github.com/acme/twin" + string(rune('a'+i)), ID: newProjectID(),
				Secrets: map[string]wireRecord{"DB": toWire(rec("TESTSECRET_u"))}})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	es, err := v.ListAll()
	if err != nil {
		t.Fatal(err)
	}
	var twins []string
	for _, e := range es {
		switch {
		case e.Name == "G":
			if e.LayerID != "" {
				t.Errorf("global LayerID = %q", e.LayerID)
			}
		case e.Name == "P":
			if e.LayerID == "" {
				t.Error("a linked project entry has no LayerID")
			}
		case e.Unlinked:
			twins = append(twins, e.LayerID)
		}
	}
	if len(twins) != 2 || twins[0] == "" || twins[1] == "" || twins[0] == twins[1] {
		t.Errorf("unlinked LayerIDs = %q", twins)
	}
	listed, err := v.List(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range listed {
		if e.Name == "P" && e.LayerID == "" {
			t.Error("List: a project entry has no LayerID")
		}
	}
}
