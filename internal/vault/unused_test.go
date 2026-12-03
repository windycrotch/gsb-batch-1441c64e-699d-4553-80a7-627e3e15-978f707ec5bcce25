package vault

import (
	"testing"
	"time"
)

// Stale records (odd/tasks/stale-secrets.md S2, S4): one predicate decides for
// list, doctor and the TUI, from an injected clock.

var unusedNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func daysAgo(n int) string { return unusedNow.AddDate(0, 0, -n).Format(time.RFC3339) }

func unusedEntry(updated string) Entry {
	return Entry{Name: "A_KEY", Layer: Global(), Record: Record{CreatedAt: updated, UpdatedAt: updated}}
}

func TestUnusedPredicate(t *testing.T) {
	boundary := unusedNow.Add(-90 * 24 * time.Hour).Format(time.RFC3339)
	past := unusedNow.Add(-90*24*time.Hour - time.Second).Format(time.RFC3339)
	cases := []struct {
		name      string
		updated   string
		use       Usage
		hasUse    bool
		days      int
		unused    bool
		never     bool
		wantSince string
	}{
		{"used recently", daysAgo(400), Usage{LastUsedAt: daysAgo(3)}, true, 90, false, false, daysAgo(3)},
		{"used long ago", daysAgo(400), Usage{LastUsedAt: daysAgo(200)}, true, 90, true, false, daysAgo(200)},
		{"never used and recent", daysAgo(10), Usage{}, false, 90, false, true, daysAgo(10)},
		{"never used and old", daysAgo(120), Usage{}, false, 90, true, true, daysAgo(120)},
		{"threshold 0 is off", daysAgo(900), Usage{LastUsedAt: daysAgo(800)}, true, 0, false, false, daysAgo(800)},
		{"threshold 0 is off for never used", daysAgo(900), Usage{}, false, 0, false, true, daysAgo(900)},
		{"exactly at the boundary is not unused", daysAgo(400), Usage{LastUsedAt: boundary}, true, 90, false, false, boundary},
		{"one second past the boundary", daysAgo(400), Usage{LastUsedAt: past}, true, 90, true, false, past},
		{"a use after an old save counts", daysAgo(500), Usage{LastUsedAt: daysAgo(1)}, true, 30, false, false, daysAgo(1)},
		{"an unparseable use date is never used", daysAgo(200), Usage{LastUsedAt: "garbage"}, true, 90, true, true, daysAgo(200)},
		{"no date at all is never flagged", "", Usage{}, false, 90, false, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			unused, since, never := Unused(unusedEntry(c.updated), c.use, c.hasUse, unusedNow, c.days)
			if unused != c.unused || never != c.never {
				t.Fatalf("unused=%v never=%v, want %v %v", unused, never, c.unused, c.never)
			}
			if c.wantSince != "" && since.Format(time.RFC3339) != c.wantSince {
				t.Fatalf("since=%s, want %s", since.Format(time.RFC3339), c.wantSince)
			}
		})
	}
}

// A replaced value is a new record with a new id: it starts with no history,
// so an old use of the previous value does not flag it.
func TestUnusedAReplacedValueStartsWithNoHistory(t *testing.T) {
	v, _ := newVault(t)
	mustPut(t, v, Global(), "A_KEY", rec("TESTSECRET_v1"))
	oldID := idOf(t, v, "A_KEY")
	if err := v.RecordUses([]string{oldID}, unusedNow.AddDate(0, 0, -300), 0); err != nil {
		t.Fatal(err)
	}
	mustPut(t, v, Global(), "A_KEY", rec("TESTSECRET_v2"))
	entries, err := v.ListAll()
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries=%d err=%v", len(entries), err)
	}
	usage, _ := v.Usage()
	u, ok := usage[entries[0].Record.ID]
	if ok {
		t.Fatal("the replaced value inherited the old history")
	}
	// Saved just now (the vault clock is the real one): not unused.
	if unused, _, never := Unused(entries[0], u, ok, time.Now(), 90); unused || !never {
		t.Fatalf("unused=%v never=%v", unused, never)
	}
}

func TestUnusedDaysFromEnvironment(t *testing.T) {
	cases := []struct {
		in      string
		days    int
		invalid bool
	}{
		{"", 90, false},
		{"  ", 90, false},
		{"90", 90, false},
		{"1", 1, false},
		{"3650", 3650, false},
		{"0", 0, false},
		{" 30 ", 30, false},
		{"3651", 90, true},
		{"-1", 90, true},
		{"abc", 90, true},
		{"1.5", 90, true},
		{"+5", 90, true},
		{"99999999999999999999", 90, true},
	}
	for _, c := range cases {
		days, invalid := UnusedDays(func(k string) string {
			if k != EnvUnusedDays {
				t.Fatalf("read %q", k)
			}
			return c.in
		})
		if days != c.days || invalid != c.invalid {
			t.Errorf("%q: days=%d invalid=%v, want %d %v", c.in, days, invalid, c.days, c.invalid)
		}
	}
}
