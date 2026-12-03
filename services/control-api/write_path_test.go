//go:build integration

package main

import (
    "strings"
    "sync"
    "sync/atomic"
    "testing"
    "time"

    "ftvx/pkg/scte35"
)

// --- the write path: convergence under concurrency and retry ---

// entriesTimes lists the entries of a window with their start.
func entriesTimes(t *testing.T, e *env, ch string, from, to int) ([]map[string]any, []time.Time) {
    t.Helper()
    got := entriesOf(e, ch, from, to)
    var starts []time.Time
    for _, x := range got {
        s, err := time.Parse(time.RFC3339, x["start"].(string))
        if err != nil { t.Fatalf("start %v: %v", x["start"], err) }
        starts = append(starts, s)
    }
    return got, starts
}

// noOverlap returns the entries of a window and fails when any two of them overlap.
func noOverlap(t *testing.T, e *env, ch string, from, to int) []map[string]any {
    t.Helper()
    got, starts := entriesTimes(t, e, ch, from, to)
    for i := 1; i < len(got); i++ {
        if starts[i].Before(starts[i-1].Add(time.Duration(got[i-1]["duration"].(float64)) * time.Second)) {
            t.Fatalf("entries overlap: %v", got)
        }
    }
    return got
}

func totalSeconds(entries []map[string]any) int {
    n := 0
    for _, x := range entries { n += int(x["duration"].(float64)) }
    return n
}

// replacing a window inside a running entry must cut that entry at the window edges: the parts outside stay, nothing
// overlaps, and a movie that runs past the window keeps its tail.
func TestSchedule_ReplaceInsideARunningEntryKeepsItsOutsideParts(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_a")
    e.asset("rw_a_m", 500)
    if r := e.call("POST", "/v1/channels/rw_a/schedule:replace", adminKey, map[string]any{
        "window": map[string]any{"from": ts(0), "to": ts(1000)}, "entries": []any{entry("content", "rw_a_m", 0, 400)},
    }); r.code != 200 { t.Fatalf("first replace: %d %s", r.code, r.body) }
    if r := e.call("POST", "/v1/channels/rw_a/schedule:replace", adminKey, map[string]any{
        "window": map[string]any{"from": ts(100), "to": ts(200)}, "entries": []any{entry("slate", "", 100, 5)},
    }); r.code != 200 { t.Fatalf("sub-window replace: %d %s", r.code, r.body) }
    got := noOverlap(t, e, "rw_a", 0, 1000)
    if len(got) != 3 || got[0]["duration"] != float64(100) || got[1]["type"] != "slate" || got[1]["duration"] != float64(5) ||
        got[2]["start"] != ts(200) || got[2]["duration"] != float64(200) || got[2]["offset_s"] != float64(200) {
        t.Fatalf("the running movie must keep its parts outside the window: %v", got)
    }
    // the 100 s of the window went and the 5 s slate took their place; the movie around the window is whole
    if totalSeconds(got) != 400-100+5 { t.Fatalf("total %d, want %d", totalSeconds(got), 400-100+5) }
}

// a replace whose entries run into an existing entry after the window must be refused, not written overlapping.
func TestSchedule_ReplaceThatWouldOverlapIsRefused(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_b")
    e.asset("rw_b_m", 500)
    e.call("POST", "/v1/channels/rw_b/schedule:replace", adminKey, map[string]any{
        "window": map[string]any{"from": ts(0), "to": ts(1000)}, "entries": []any{entry("content", "rw_b_m", 100, 100)},
    })
    before := e.call("GET", "/v1/channels/rw_b", adminKey, nil).json()["schedule_version"]
    r := e.call("POST", "/v1/channels/rw_b/schedule:replace", adminKey, map[string]any{
        "window": map[string]any{"from": ts(0), "to": ts(50)}, "entries": []any{entry("slate", "", 10, 95)},
    })
    if r.code != 400 { t.Fatalf("a replace that would overlap an entry after the window: %d %s", r.code, r.body) }
    if v := e.call("GET", "/v1/channels/rw_b", adminKey, nil).json()["schedule_version"]; v != before {
        t.Fatalf("version changed by a refused replace: %v -> %v", before, v)
    }
}

// a dry run is a check: it writes nothing, and reports the version of the schedule it checked.
func TestSchedule_DryRunWritesNothing(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_c")
    e.asset("rw_c_m", 100)
    path := "/v1/channels/rw_c/schedule:replace"
    e.call("POST", path, adminKey, replaceBody(entry("content", "rw_c_m", 0, 100)))
    before := e.call("GET", "/v1/channels/rw_c", adminKey, nil).json()["schedule_version"]
    n := len(entriesOf(e, "rw_c", 0, 1000))
    r := e.call("POST", path+"?dry_run=true", adminKey, replaceBody(entry("slate", "", 10, 5)))
    if r.code != 200 || r.json()["valid"] != true { t.Fatalf("dry run: %d %s", r.code, r.body) }
    if v := e.call("GET", "/v1/channels/rw_c", adminKey, nil).json()["schedule_version"]; v != before || len(entriesOf(e, "rw_c", 0, 1000)) != n {
        t.Fatalf("a dry run changed the schedule: version %v -> %v", before, v)
    }
}

// an "in" with no break on the air is 409 and leaves the schedule untouched.
func TestSCTE35_InWithNoBreakIsRefusedAndChangesNothing(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_d")
    e.asset("rw_d_m", 100)
    e.call("POST", "/v1/channels/rw_d/schedule:replace", adminKey, replaceBody(entry("content", "rw_d_m", 0, 100)))
    e.now = fixed.Add(10 * time.Second)
    before, n := e.call("GET", "/v1/channels/rw_d", adminKey, nil).json()["schedule_version"], len(entriesOf(e, "rw_d", 0, 1000))
    in, _ := scte35.In(1)
    if r := e.call("POST", "/v1/channels/rw_d/scte35", adminKey, map[string]any{"message": scte35.Hex(in)}); r.code != 409 {
        t.Fatalf("in with nothing to end: %d %s", r.code, r.body)
    }
    if v := e.call("GET", "/v1/channels/rw_d", adminKey, nil).json()["schedule_version"]; v != before || len(entriesOf(e, "rw_d", 0, 1000)) != n {
        t.Fatalf("a refused in changed the schedule")
    }
}

// an out that carries a fractional break_duration airs the next whole second, never less than the message asks for.
func TestSCTE35_OutRoundsUpToWholeSeconds(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_e")
    e.asset("rw_e_m", 600)
    e.call("POST", "/v1/channels/rw_e/schedule:replace", adminKey, replaceBody(entry("content", "rw_e_m", 0, 300)))
    e.now = fixed.Add(10 * time.Second)
    msg, _ := scte35.Encode(scte35.SpliceInsert{EventID: 3, Out: true, Immediate: true, DurationTicks: 12*scte35.TickRate + scte35.TickRate/2, AutoReturn: true})
    if r := e.call("POST", "/v1/channels/rw_e/scte35", adminKey, map[string]any{"message": scte35.Hex(msg)}); r.code != 200 {
        t.Fatalf("out: %d %s", r.code, r.body)
    }
    got := entriesOf(e, "rw_e", 0, 1000)
    if len(got) != 3 || got[1]["type"] != "ad_break" || got[1]["duration"] != float64(13) {
        t.Fatalf("12.5 s must air 13 s: %v", got)
    }
}

// a command at a time that is not a whole second is taken at the next whole second, not refused.
func TestCommands_FractionalAtIsRoundedUp(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_f")
    e.asset("rw_f_m", 400)
    e.call("POST", "/v1/channels/rw_f/schedule:replace", adminKey, replaceBody(entry("content", "rw_f_m", 0, 300)))
    e.now = fixed.Add(10 * time.Second)
    frac := fixed.Add(30*time.Second + 700*time.Millisecond).Format(time.RFC3339Nano)
    r := e.call("POST", "/v1/channels/rw_f/commands", adminKey, map[string]any{"type": "slate", "duration": 5, "at": frac})
    if r.code != 200 || r.json()["effective_at"] != ts(31) { t.Fatalf("fractional at: %d %s", r.code, r.body) }
}

// a replay returns the first answer byte for byte, warnings and all, and its version does not move.
func TestIdempotency_ReplayIsTheFirstAnswer(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_j")
    e.asset("rw_j_m", 400)
    e.call("POST", "/v1/channels/rw_j/schedule:replace", adminKey, replaceBody(entry("content", "rw_j_m", 0, 300)))
    e.now = fixed.Add(10 * time.Second)
    pts := uint64(100)
    msg, _ := scte35.Encode(scte35.SpliceInsert{EventID: 9, Out: true, PTS: &pts, DurationTicks: 20 * scte35.TickRate})
    first := e.call("POST", "/v1/channels/rw_j/scte35", adminKey, map[string]any{"message": scte35.Hex(msg)}, "Idempotency-Key", "s")
    again := e.call("POST", "/v1/channels/rw_j/scte35", adminKey, map[string]any{"message": scte35.Hex(msg)}, "Idempotency-Key", "s")
    if first.code != 200 || again.code != 200 || again.hdr.Get("Idempotent-Replay") != "true" {
        t.Fatalf("replay: %d %d %v", first.code, again.code, again.hdr)
    }
    if string(first.body) != string(again.body) { t.Fatalf("the replay is not the first answer:\n%s\n%s", first.body, again.body) }
    if !contains(string(again.body), "splice_time") { t.Fatalf("the warning of the first answer is missing: %s", again.body) }
}

// with one key and always the same body, exactly one request is applied under any concurrency.
func TestIdempotency_ConcurrentReplaysOfReplaceApplyOnce(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_g")
    body := replaceBody(entry("slate", "", 10, 5))
    var wg sync.WaitGroup
    var replays atomic.Int32
    for i := 0; i < 10; i++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            r := e.call("POST", "/v1/channels/rw_g/schedule:replace", adminKey, body, "Idempotency-Key", "same")
            if r.code != 200 { t.Errorf("replay: %d %s", r.code, r.body); return }
            if r.hdr.Get("Idempotent-Replay") == "true" { replays.Add(1) }
        }()
    }
    wg.Wait()
    if replays.Load() != 9 { t.Fatalf("%d of 10 were replays: exactly one must be applied", replays.Load()) }
    if v := e.call("GET", "/v1/channels/rw_g", adminKey, nil).json()["schedule_version"]; v != float64(1) { t.Fatalf("the schedule changed %v times", v) }
}

// replacing, commanding and SCTE-35 at once on one channel: every write lands, no two entries overlap, and the total
// length of the schedule only grows by what the requests added.
func TestWritePath_ConcurrentReplaceCommandAndSCTE35(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_h")
    e.asset("rw_h_m", 900)
    e.call("POST", "/v1/channels/rw_h/schedule:replace", adminKey, map[string]any{
        "window": map[string]any{"from": ts(0), "to": ts(1000)}, "entries": []any{entry("content", "rw_h_m", 0, 800)},
    })
    e.now = fixed.Add(10 * time.Second)
    out, _ := scte35.Out(11, 6)
    var wg sync.WaitGroup
    var applied atomic.Int32
    for i := 0; i < 6; i++ {
        i := i
        wg.Add(3)
        go func() { defer wg.Done(); r := e.call("POST", "/v1/channels/rw_h/commands", adminKey, map[string]any{"type": "slate", "duration": 3, "at": ts(30 + 20*i)}); if r.code == 200 { applied.Add(1) } else { t.Errorf("slate: %d %s", r.code, r.body) } }()
        go func() { defer wg.Done(); r := e.call("POST", "/v1/channels/rw_h/commands", adminKey, map[string]any{"type": "ad_break", "duration": 4, "at": ts(300 + 60*i)}); if r.code == 200 { applied.Add(1) } else { t.Errorf("ad break: %d %s", r.code, r.body) } }()
        go func() { defer wg.Done(); r := e.call("POST", "/v1/channels/rw_h/scte35", adminKey, map[string]any{"message": scte35.Hex(out)}); if r.code != 200 && r.code != 409 { t.Errorf("scte35: %d %s", r.code, r.body) } }()
    }
    wg.Wait()
    got := noOverlap(t, e, "rw_h", 0, 1000)
    if applied.Load() != 12 { t.Fatalf("%d commands applied, want 12", applied.Load()) }
    // six slates (18 s), six ad breaks (24 s) and the SCTE-35 break (6 s) were cut in; the 800 s movie keeps its length
    if totalSeconds(got) != 800+18+24+6 { t.Fatalf("the schedule is %d s long, want %d", totalSeconds(got), 800+18+24+6) }
}

// a failed request — a bad entry, a stale If-Match, a reused key, nothing to skip — never moves the version and never
// leaves half an entry.
func TestWritePath_FailuresChangeNothing(t *testing.T) {
    e := newEnv(t)
    e.channel("rw_i")
    e.asset("rw_i_m", 100)
    e.call("POST", "/v1/channels/rw_i/schedule:replace", adminKey, replaceBody(entry("content", "rw_i_m", 0, 100)))
    key := "k"
    e.call("POST", "/v1/channels/rw_i/schedule:replace", adminKey, replaceBody(entry("slate", "", 10, 5)), "Idempotency-Key", key)
    e.now = fixed.Add(1000 * time.Second)
    before, n := e.call("GET", "/v1/channels/rw_i", adminKey, nil).json()["schedule_version"], len(entriesOf(e, "rw_i", 0, 2000))
    failures := []struct{ name string; r reply; want int }{
        {"an invalid entry", e.call("POST", "/v1/channels/rw_i/schedule:replace", adminKey, replaceBody(entry("slate", "", 10, 5), entry("movie", "", 20, 1))), 400},
        {"an overlapping replace", e.call("POST", "/v1/channels/rw_i/schedule:replace", adminKey, replaceBody(entry("slate", "", 10, 5), entry("slate", "", 12, 5))), 400},
        {"a stale If-Match", e.call("POST", "/v1/channels/rw_i/schedule:replace", adminKey, replaceBody(entry("slate", "", 10, 5)), "If-Match", `"0"`), 412},
        {"a reused key", e.call("POST", "/v1/channels/rw_i/schedule:replace", adminKey, replaceBody(entry("slate", "", 10, 7)), "Idempotency-Key", key), 422},
        {"nothing to skip", e.call("POST", "/v1/channels/rw_i/commands", adminKey, map[string]any{"type": "skip"}), 409},
        {"an unregistered asset", e.call("POST", "/v1/channels/rw_i/commands", adminKey, map[string]any{"type": "insert", "asset_id": "ghost"}), 400},
    }
    for _, f := range failures {
        if f.r.code != f.want { t.Errorf("%s: %d %s (want %d)", f.name, f.r.code, f.r.body, f.want) }
    }
    after, m := e.call("GET", "/v1/channels/rw_i", adminKey, nil).json()["schedule_version"], len(entriesOf(e, "rw_i", 0, 2000))
    if after != before || m != n { t.Fatalf("a failed request changed the schedule: version %v -> %v, %d -> %d entries", before, after, n, m) }
}

func contains(s, sub string) bool { return len(sub) == 0 || (len(s) >= len(sub) && strings.Contains(s, sub)) }
