package main

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "net/http"
    "strings"
    "time"

    "github.com/go-chi/chi/v5"

    "ftvx/pkg/models"
    "ftvx/pkg/schedule"
    "ftvx/pkg/scte35"
    "ftvx/pkg/storage"
)

type commandIn struct {
    Type     string `json:"type"`     // ad_break, insert, skip or slate
    At       string `json:"at"`       // empty or "now": as soon as possible; or an RFC 3339 time
    Duration int    `json:"duration"` // seconds; for insert it defaults to the duration of the asset
    AssetID  string `json:"asset_id"`
    URI      string `json:"uri"`
    Category string `json:"category"`
    SCTE35   string `json:"scte35"` // hex of a splice_info_section for an ad break

    onlyBreak bool // skip only if an ad break is on the air (the return message of SCTE-35)
}

const maxCommandSeconds = 4 * 3600

// command acts on the air: it edits the schedule so that the change reaches the stream as soon as the engine allows.
func (s *server) command(w http.ResponseWriter, r *http.Request) {
    ch, err := s.st.GetChannelChecked(r.Context(), chi.URLParam(r, "channel_id"))
    if err != nil { s.fail(w, err); return }
    body, err := readBody(r)
    if err != nil { s.fail(w, err); return }
    var in commandIn
    if err := decodeStrict(body, &in); err != nil { s.fail(w, err); return }
    key, err := idemKey(r)
    if err != nil { s.fail(w, err); return }
    // A repeat is answered before anything else is looked at: a cue time that has gone by since must not turn a retry
    // into a refusal. Only an error is acted on here; when the key is new the request goes its normal way.
    if res, found, err := s.st.ReplayOf(r.Context(), ch.ID, key, bodyHash(ch.ID, "command", body)); err != nil {
        s.fail(w, err); return
    } else if found {
        s.answerCommand(w, commandResult{version: res.Version, replayed: true, stored: res.Response})
        return
    }
    res, err := s.runCommand(r.Context(), ch, in, key, bodyHash(ch.ID, "command", body), nil)
    if err != nil { s.fail(w, err); return }
    s.answerCommand(w, res)
}

// answerCommand writes the answer that was built inside the transaction and kept for repeats: a replay carries exact
// the same bytes as the first answer. Only the replay header and the status differ between a first answer and a repeat.
func (s *server) answerCommand(w http.ResponseWriter, res commandResult) {
    w.Header().Set("ETag", etag(res.version))
    if res.replayed { w.Header().Set("Idempotent-Replay", "true") }
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(200)
    _, _ = w.Write(res.stored)
}

type commandResult struct {
    Type        string    `json:"type"`
    EffectiveAt time.Time `json:"effective_at"` // when the change reaches the air
    Version     int64     `json:"version"`
    Entries     int       `json:"entries"` // entries written
    Warnings    []string  `json:"warnings,omitempty"`
    version     int64
    replayed    bool
    stored      []byte
}

// answerBytes is the answer of the command, with the given warnings. It is built once, inside the transaction, and that
// is the answer both to the first request and to every repeat of it.
func (c commandResult) answerBytes(warnings []string) []byte {
    o := c
    o.Warnings = warnings
    b, _ := json.Marshal(o)
    return b
}

// earliest is the first whole second at which a command sent now can air, at or after now + CUE_LEAD_S.
// A whole second is required: every segment lasts one second, so a cue cannot land between two of them.
func (s *server) earliest() time.Time {
    t := s.now().Add(s.cueLead)
    if rem := t.Nanosecond(); rem != 0 { t = t.Add(time.Second - time.Duration(rem)) }
    return t.Truncate(time.Second)
}

// commandAt is the second a command reaches the air: the earliest possible one, or the one in the request.
// A request time that is not a whole second is taken as the next whole second at or after it: the engine cannot
// change anything between two segments, so refusing the request would only make the caller round it itself.
func (s *server) commandAt(in commandIn) (time.Time, error) {
    at := s.earliest()
    if in.At == "" || in.At == "now" { return at, nil }
    t, err := time.Parse(time.RFC3339, in.At)
    if err != nil { return time.Time{}, &schedule.Problem{Field: "at", Msg: `must be "now" or an RFC 3339 time`} }
    if rem := t.Nanosecond(); rem != 0 {
        // round up, not down: a cue must not air before the moment the caller named
        t = t.Add(time.Second - time.Duration(rem))
    }
    t = t.UTC().Truncate(time.Second)
    if t.Before(at) { return time.Time{}, &schedule.Problem{Field: "at", Msg: fmt.Sprintf("is too soon, the earliest moment is %s", at.Format(time.RFC3339))} }
    return t, nil
}

func (s *server) runCommand(ctx context.Context, ch models.Channel, in commandIn, key, hash string, warnings []string) (commandResult, error) {
    switch in.Type {
    case "ad_break", "slate", "insert", "skip":
    default:
        return commandResult{}, &schedule.Problem{Field: "type", Msg: "must be ad_break, insert, skip or slate"}
    }
    at, err := s.commandAt(in)
    if err != nil { return commandResult{}, err }
    ins, err := s.inserted(ctx, in)
    if err != nil { return commandResult{}, err }

    var out commandResult
    res, err := s.st.EditSchedule(ctx, ch.ID, nil, key, hash, func(rd storage.Reader) (storage.Change, error) {
        end, err := rd.Horizon()
        if err != nil { return storage.Change{}, err }
        if end.Before(at) { end = at }
        existing, err := rd.Range(at, end.Add(time.Second))
        if err != nil { return storage.Change{}, err }
        if len(existing) > schedule.MaxEntries { return storage.Change{}, &schedule.Problem{Field: "schedule", Msg: "too long to edit in one step"} }
        var ed schedule.Edit
        if in.Type == "skip" {
            if in.onlyBreak {
                onAir := false
                for _, e := range existing { if e.Type == "ad_break" && !e.Start.After(at) && e.Start.Add(time.Duration(e.DurationS)*time.Second).After(at) { onAir = true } }
                if !onAir { return storage.Change{}, schedule.ErrNothing{Msg: "no ad break is on the air at that moment"} }
            }
            ed, err = schedule.Skip(existing, at)
        } else {
            ed, err = schedule.InsertShift(existing, at, ins)
        }
        if err != nil { return storage.Change{}, err }
        if _, err := schedule.CheckEntries(ed.Entries, ed.From, ed.To); err != nil { return storage.Change{}, err }
        out = commandResult{Type: in.Type, EffectiveAt: at, Entries: len(ed.Entries)}
        // the answer built here is what a replay returns, byte for byte; the same struct is the answer to this request
        return storage.Change{From: ed.From, To: ed.To, Entries: ed.Entries,
            Response: func(v int64) []byte { o := out; o.Version = v; return o.answerBytes(warnings) }}, nil
    })
    if err != nil { return commandResult{}, err }
    out.Version, out.version = res.Version, res.Version
    out.replayed, out.stored = res.Replayed, res.Response
    return out, nil
}

// inserted builds the entry that a command puts on the air (nothing for skip).
func (s *server) inserted(ctx context.Context, in commandIn) (models.TimelineEntry, error) {
    var e models.TimelineEntry
    switch in.Type {
    case "skip":
        return e, nil
    case "ad_break":
        e = models.TimelineEntry{Type: "ad_break", DurationS: in.Duration, Category: in.Category, SCTE35: in.SCTE35}
        if in.AssetID != "" || in.URI != "" { return e, &schedule.Problem{Field: "asset_id", Msg: "an ad_break has no asset: the ads service chooses what to play"} }
        if e.Category == "" { e.Category = "midroll" }
    case "slate":
        e = models.TimelineEntry{Type: "slate", DurationS: in.Duration}
    case "insert":
        e = models.TimelineEntry{Type: "content", AssetID: in.AssetID, URI: in.URI, DurationS: in.Duration}
        if e.AssetID == "" && e.URI == "" { return e, &schedule.Problem{Field: "asset_id", Msg: "insert needs an asset_id or a uri"} }
        if e.AssetID != "" {
            a, err := s.st.GetAssetChecked(ctx, e.AssetID)
            if errors.Is(err, storage.ErrNotFound) { return e, &schedule.Problem{Field: "asset_id", Msg: "this asset is not registered"} }
            if err != nil { return e, err }
            if e.DurationS == 0 { e.DurationS = a.DurationS }
        }
    }
    if e.DurationS < 1 || e.DurationS > maxCommandSeconds {
        return e, &schedule.Problem{Field: "duration", Msg: fmt.Sprintf("is required, between 1 and %d seconds", maxCommandSeconds)}
    }
    if strings.TrimSpace(e.Category) != e.Category { return e, &schedule.Problem{Field: "category", Msg: "has spaces around it"} }
    return e, nil
}

// scte35 takes a SCTE-35 message from an upstream system: "out of the network" starts an ad break of the length it
// carries, "return to the network" ends the break that is on the air.
func (s *server) scte35(w http.ResponseWriter, r *http.Request) {
    ch, err := s.st.GetChannelChecked(r.Context(), chi.URLParam(r, "channel_id"))
    if err != nil { s.fail(w, err); return }
    body, err := readBody(r)
    if err != nil { s.fail(w, err); return }
    var in struct {
        Message string `json:"message"` // the splice_info_section, hex (with or without 0x) or base64
        At      string `json:"at"`      // optional: when to apply it (default: as soon as possible)
    }
    if err := decodeStrict(body, &in); err != nil { s.fail(w, err); return }
    key, err := idemKey(r)
    if err != nil { s.fail(w, err); return }
    // a repeat is answered before the message is looked at, so that a returning "in" is still a replay after the break
    // it ended has gone by
    if res, found, err := s.st.ReplayOf(r.Context(), ch.ID, key, bodyHash(ch.ID, "scte35", body)); err != nil {
        s.fail(w, err); return
    } else if found {
        s.answerCommand(w, commandResult{version: res.Version, replayed: true, stored: res.Response})
        return
    }
    raw, err := scte35.Parse(in.Message)
    if err != nil { s.fail(w, &schedule.Problem{Field: "message", Msg: err.Error()}); return }
    sec, err := scte35.Decode(raw)
    if err != nil { s.fail(w, &schedule.Problem{Field: "message", Msg: err.Error()}); return }
    if sec.Insert == nil { s.fail(w, &schedule.Problem{Field: "message", Msg: "only splice_insert is understood"}); return }
    ins := sec.Insert
    if ins.Cancel { s.fail(w, &schedule.Problem{Field: "message", Msg: "splice_event_cancel_indicator is not supported"}); return }

    cmd := commandIn{At: in.At}
    var warnings []string
    if ins.Out {
        secs := int((ins.DurationTicks + scte35.TickRate - 1) / scte35.TickRate)
        if secs < 1 { s.fail(w, &schedule.Problem{Field: "message", Msg: "a message that starts a break must carry its break_duration"}); return }
        cmd.Type, cmd.Duration, cmd.SCTE35 = "ad_break", secs, scte35.Hex(raw)
        if !ins.Immediate { warnings = append(warnings, "splice_time is not used: the break starts at effective_at") }
    } else {
        // return to the network: end the ad break that is on the air, and only that. Ending is the same edit as a skip,
        // but it is refused unless a break is on the air, so a return with nothing to end changes nothing.
        cmd.Type, cmd.onlyBreak = "skip", true
    }
    res, err := s.runCommand(r.Context(), ch, cmd, key, bodyHash(ch.ID, "scte35", body), warnings)
    if err != nil { s.fail(w, err); return }
    s.answerCommand(w, res)
}
