package main

import (
    "testing"
    "time"

    "ftvx/pkg/logger"
)

// CUE_LEAD_S and the whole second of a cue time are decided on fake time: the same second on every machine and at every
// hour, without a database.
func TestCommandTime_RoundsUpToTheNextWholeSecond(t *testing.T) {
    base := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
    lead := 3 * time.Second
    cases := []struct {
        name string
        now  time.Time
        at   string
        want time.Time
        code int // 0: fine
    }{
        {"now, on the second", base, "", base.Add(3 * time.Second), 0},
        {"now, just past the second", base.Add(400 * time.Millisecond), "", base.Add(4 * time.Second), 0},
        {"now, just before the next second", base.Add(950 * time.Millisecond), "", base.Add(4 * time.Second), 0},
        {"a time on the second", base, base.Add(20 * time.Second).Format(time.RFC3339), base.Add(20 * time.Second), 0},
        {"a time between seconds", base, base.Add(20*time.Second + 700*time.Millisecond).Format(time.RFC3339Nano), base.Add(21 * time.Second), 0},
        {"exactly at the lead, fractional: never earlier than asked and never before the lead",
            base.Add(200 * time.Millisecond), base.Add(3200 * time.Millisecond).Format(time.RFC3339Nano), base.Add(4 * time.Second), 0},
        {"too soon", base, base.Add(2 * time.Second).Format(time.RFC3339), time.Time{}, 400},
        {"nonsense", base, "yesterday", time.Time{}, 400},
    }
    for _, c := range cases {
        s := newServer(nil, nil, logger.Setup(), lead)
        s.now = func() time.Time { return c.now }
        at, err := s.commandAt(commandIn{At: c.at})
        if c.code != 0 {
            if err == nil {
                t.Errorf("%s: expected a refusal, got %v", c.name, at)
            }
            continue
        }
        if err != nil {
            t.Errorf("%s: %v", c.name, err)
            continue
        }
        if !at.Equal(c.want) {
            t.Errorf("%s: effective_at %v, want %v", c.name, at, c.want)
        }
        if at.Nanosecond() != 0 {
            t.Errorf("%s: %v is not a whole second", c.name, at)
        }
        // a cue must never be earlier than now + CUE_LEAD_S
        if earliest := c.now.Add(lead); at.Before(earliest) {
            t.Errorf("%s: %v is before now+lead (%v)", c.name, at, earliest)
        }
    }
}
