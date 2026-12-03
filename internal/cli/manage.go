package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/audit"
	"github.com/qbitdevz/qbit-vault/internal/broker"
	"github.com/qbitdevz/qbit-vault/internal/grants"
	"github.com/qbitdevz/qbit-vault/internal/prompt"
	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
	"github.com/qbitdevz/qbit-vault/internal/refusal"
	"github.com/qbitdevz/qbit-vault/internal/secret"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

// coolingDown reports whether name is in its per-session cooldown.
func (g *globals) coolingDown(s *session, name string) (bool, error) {
	on := false
	err := g.mutateGrants(io.Discard, s, func(st *grants.Store) (bool, error) {
		_, on = grants.CoolingDown(st, name, g.Session, clock())
		return false, nil
	})
	return on, err
}

// coolDown starts the cooldown of name after a decline (R-CAP-05), best
// effort: a failure only means the agent may ask again sooner.
func (g *globals) coolDown(s *session, name string) {
	_ = g.mutateGrants(io.Discard, s, func(st *grants.Store) (bool, error) {
		grants.Cool(st, name, g.Session, clock())
		return true, nil
	})
}

// coolingDownIn reports whether name is cooling down in this session or, in
// any of layers, for every session.
func (g *globals) coolingDownIn(s *session, name string, layers []string) (bool, error) {
	on := false
	err := g.mutateGrants(io.Discard, s, func(st *grants.Store) (bool, error) {
		_, on = grants.CoolingDown(st, name, g.Session, clock())
		for _, l := range layers {
			on = on || grants.CoolingDownShared(st, name, l, clock())
		}
		return false, nil
	})
	return on, err
}

// coolDownIn is coolDown plus the all-sessions cooldown of name in layers.
func (g *globals) coolDownIn(s *session, name string, layers []string) {
	_ = g.mutateGrants(io.Discard, s, func(st *grants.Store) (bool, error) {
		grants.Cool(st, name, g.Session, clock())
		for _, l := range layers {
			grants.CoolShared(st, name, l, clock())
		}
		return true, nil
	})
}

// Manage is CONTRACT.md § manage (R-API-07, R-API-08): the agent proposes,
// the user confirms out of band, and only then the change is applied. A
// decline starts the same cooldown as request. Only replace can create a
// grant, and only the one the user picks in its single decision (approve,
// for how long the new value may be used, or replace only): a replaced value
// drops its old grants, and asking for a new one right after would be a
// second dialog for the same intent.
func (b *cliBackend) Manage(ctx context.Context, e broker.Envelope, r broker.ManageRequest) (broker.ManageResponse, error) {
	g := b.hot(e)
	g.ctx = ctx
	g.unlock = agentUnlock{names: []string{r.Name}, layer: r.Layer}
	loc := g.loc()
	s, err := g.openSession()
	if err != nil {
		return broker.ManageResponse{}, asRefusal(err)
	}
	defer s.close()
	if on, err := g.coolingDown(s, r.Name); err != nil {
		return broker.ManageResponse{}, asRefusal(err)
	} else if on {
		return broker.ManageResponse{}, refusal.New(refusal.RateLimited, r.Name)
	}
	en, err := findEntry(s, r.Name, layerFlags{global: r.Layer == "global", project: r.Layer == "project"}, e.Cwd)
	if err != nil {
		return broker.ManageResponse{}, asRefusal(err)
	}
	defer en.Record.Value.Wipe()
	// Changing a paused project layer is refused before any dialog; removing
	// from it narrows access and stays allowed.
	if r.Action != "remove" {
		if err := pausedLayer(s.v, en.Layer, r.Name); err != nil {
			return broker.ManageResponse{}, asRefusal(err)
		}
	}

	var to vault.Layer
	targetExists := false
	if r.Action == "move" {
		if to, err = (layerFlags{global: r.To == "global", project: r.To == "project"}).pick(e.Cwd); err != nil {
			return broker.ManageResponse{}, asRefusal(err)
		}
		if err := pausedLayer(s.v, to, r.Name); err != nil {
			return broker.ManageResponse{}, asRefusal(err)
		}
		if t, terr := findEntry(s, r.Name, layerFlags{global: r.To == "global", project: r.To == "project"}, e.Cwd); terr == nil {
			t.Record.Value.Wipe()
			targetExists = true
		}
	}
	rec := en.Record
	diff := ""
	if r.Action == "edit" {
		diff = applyChanges(loc, &rec, r.Changes)
	}
	if r.Action == "revert" {
		// Nothing to restore is answered before any dialog. diff carries the
		// time the previous value was replaced, for the question only.
		until, ok := en.Record.PreviousUntil()
		if !ok {
			return broker.ManageResponse{}, noPreviousValue(r.Name)
		}
		diff = replacedOnText(until)
	}

	ask, err := g.backend()
	if err != nil {
		return broker.ManageResponse{}, refusal.New(refusal.Internal, "").WithMessage(msgNoPrompt)
	}
	release, err := g.takeDialogTurn()
	if err != nil {
		return broker.ManageResponse{}, err
	}
	defer release()
	audited := func(outcome string) {
		g.record(io.Discard, audit.Record{Event: audit.EventManage, Names: []string{r.Name}, Layer: auditLayer(en.Layer),
			By: "agent", Reason: r.Reason, Detail: r.Action, Outcome: outcome})
	}
	declined := func() error {
		g.coolDown(s, r.Name)
		audited("declined")
		return refusal.New(refusal.UserDeclined, r.Name)
	}
	q := manageQuestion(loc, prompt.RequesterIn(loc, hostOf(e.Session), ""), r, en.Layer, to, targetExists, diff)
	var (
		ok         bool
		grantScope grants.Scope // replace: the permission picked with it, if any
	)
	if r.Action == "replace" {
		scopes := agentScopes(g.allowedScopes(r.Name, en.Layer, en.Record.Sensitive, scopeOrder))
		_, def := scopeLabels(loc, scopes, grants.ScopeOnce, true) // once preselected, even next to session
		opts := make([]string, 0, len(scopes)+2)
		for _, sc := range scopes {
			opts = append(opts, replaceOption(loc, sc))
		}
		opts = append(opts, loc.T("opt.replace_ask"), loc.T("opt.dont_replace"))
		var i int
		i, err = ask.Choose(q, opts, def)
		ok = err == nil && i < len(opts)-1
		if ok && i < len(scopes) {
			grantScope = scopes[i]
		}
	} else {
		ok, err = ask.Confirm(q)
	}
	switch {
	case g.callGone():
		return broker.ManageResponse{}, errCallCancelled()
	case errors.Is(err, prompt.ErrUnavailable):
		return broker.ManageResponse{}, refusal.New(refusal.Internal, "").WithMessage(msgNoPrompt)
	case err != nil && !gaveUp(err):
		return broker.ManageResponse{}, asRefusal(mapErr(err, ""))
	case err != nil || !ok:
		return broker.ManageResponse{}, declined()
	}

	ed := newGrantsEditor()
	var after *string
	switch r.Action {
	case "remove":
		_, err = s.v.RemoveWithGrants(en.Layer, r.Name, ed)
	case "edit":
		_, err = s.v.EditWithGrants(en.Layer, r.Name, rec, ed)
		after = ptr(layerName(en.Layer))
	case "move":
		_, err = s.v.MoveWithGrants(r.Name, en.Layer, to, true, ed)
		after = ptr(layerName(to))
	case "revert":
		_, err = s.v.RevertWithGrants(en.Layer, r.Name, ed)
		after = ptr(layerName(en.Layer))
	case "replace":
		sec, aerr := ask.Secret(prompt.SecretRequest{Name: r.Name, Reason: r.Reason, Host: hostOf(e.Session),
			Session: e.Session, Project: layerRequest(en.Layer), Existing: true})
		if g.callGone() {
			return broker.ManageResponse{}, errCallCancelled()
		}
		if aerr != nil {
			if gaveUp(aerr) {
				return broker.ManageResponse{}, declined()
			}
			return broker.ManageResponse{}, refusal.New(refusal.Internal, "").WithMessage(msgNoPrompt)
		}
		raw := sec.Reveal()
		sec.Wipe()
		defer clear(raw)
		v := bytes.TrimSpace(raw)
		if len(v) == 0 || len(v) > maxValueBytes {
			return broker.ManageResponse{}, refusal.New(refusal.Internal, "").WithMessage("empty or too large value")
		}
		reviewed, rerr := reviewValue(ask, loc, r.Name, v)
		if g.callGone() {
			return broker.ManageResponse{}, errCallCancelled()
		}
		if rerr != nil {
			if gaveUp(rerr) {
				return broker.ManageResponse{}, declined()
			}
			return broker.ManageResponse{}, refusal.New(refusal.Internal, "").WithMessage(msgNoPrompt)
		}
		defer clear(reviewed)
		found, ferr := s.sameValues([]typedValue{{name: r.Name, layer: en.Layer, value: reviewed}})
		if ferr != nil {
			return broker.ManageResponse{}, asRefusal(mapErr(ferr, r.Name))
		}
		cerr := confirmSameValues(ask, loc, found)
		if g.callGone() {
			return broker.ManageResponse{}, errCallCancelled()
		}
		if cerr != nil {
			if gaveUp(cerr) {
				return broker.ManageResponse{}, declined()
			}
			return broker.ManageResponse{}, refusal.New(refusal.Internal, "").WithMessage(msgNoPrompt)
		}
		rec.Value = secret.New(r.Name, reviewed)
		_, err = s.v.ReplaceWithGrants(en.Layer, r.Name, rec, ed)
		after = ptr(layerName(en.Layer))
	}
	if errors.Is(err, vault.ErrNoPrevious) {
		return broker.ManageResponse{}, noPreviousValue(r.Name) // it expired while the dialog was open
	}
	if err != nil {
		return broker.ManageResponse{}, asRefusal(mapErr(err, r.Name))
	}
	audited("applied")
	if grantScope != "" {
		// The value is already replaced: a grant that cannot be stored now only
		// means the next exec asks for one (grant_required), so the replace
		// still reports success instead of a failure the agent would retry.
		_ = g.grantReplaced(s, r.Name, en.Layer, en.Record.Sensitive, grantScope, e.Cwd)
	}
	g.pushAfter(context.Background(), stderrOf(g), s)
	return broker.ManageResponse{OK: true, Applied: true, Action: r.Action, Name: r.Name, Layer: after}, nil
}

func ptr(s string) *string { return &s }

// noPreviousValue is the refusal of a revert with nothing to restore: the name
// and fixed text only, never a value or a time.
func noPreviousValue(name string) refusal.Refusal {
	return refusal.New(refusal.Internal, "").WithMessage(name + " has no previous value to restore").WithHint(refusal.HintNoPreviousValue)
}

// replacedOnText is when a previous value was replaced, given the end of its
// window, as the dialogs and the terminal show it.
func replacedOnText(until time.Time) string {
	return until.Add(-vault.PreviousRetention).UTC().Format("2006-01-02 15:04 UTC")
}

// grantReplaced creates the grant the user picked together with a replace,
// on the new record, through the same prompt-token path as request.
func (g *globals) grantReplaced(s *session, name string, layer vault.Layer, sensitive bool, scope grants.Scope, cwd string) error {
	now, err := findEntry(s, name, layerFlags{global: !layer.Project, project: layer.Project}, cwd)
	if err != nil {
		return err
	}
	now.Record.Value.Wipe()
	cmd := quiet()
	req := g.grantRequest(name, layer, now.Record.ID, scope, 0, sensitive)
	hash, err := g.promptToken(cmd, s, req)
	if err != nil {
		return err
	}
	_, err = g.create(cmd, s, req, hash)
	return err
}

// applyChanges edits rec and returns the before/after diff the user sees.
// Clearing sensitive or emptying an allowlist widens access and is marked.
func applyChanges(loc i18n.Locale, rec *vault.Record, c *broker.ManageChanges) string {
	var parts []string
	list := func(l []string) string {
		if len(l) == 0 {
			return loc.T("diff.any")
		}
		return strings.Join(l, ",")
	}
	if c.Description != nil {
		parts = append(parts, fmt.Sprintf("description: %q -> %q", rec.Description, *c.Description))
		rec.Description = *c.Description
	}
	if c.Sensitive != nil {
		p := fmt.Sprintf("sensitive: %t -> %t", rec.Sensitive, *c.Sensitive)
		if rec.Sensitive && !*c.Sensitive {
			p += loc.T("diff.widening")
		}
		parts = append(parts, p)
		rec.Sensitive = *c.Sensitive
	}
	for _, f := range []struct {
		label string
		cur   *[]string
		next  *[]string
	}{{"binaries", &rec.Binaries, c.Binaries}, {"hosts", &rec.Hosts, c.Hosts}} {
		if f.next == nil {
			continue
		}
		next := cleanList(*f.next) // what is stored, so what the user is told
		p := fmt.Sprintf("%s: %s -> %s", f.label, list(*f.cur), list(next))
		if len(*f.cur) > 0 && len(next) == 0 {
			p += loc.T("diff.widening")
		}
		parts = append(parts, p)
		*f.cur = next
	}
	return strings.Join(parts, "; ")
}

func manageQuestion(loc i18n.Locale, who string, r broker.ManageRequest, from, to vault.Layer, targetExists bool, diff string) string {
	var what string
	switch r.Action {
	case "move":
		what = loc.T("what.move", r.Name, whereText(loc, from), whereText(loc, to))
		if targetExists {
			what += loc.T("what.move_over", r.Name)
		}
	case "edit":
		what = loc.T("what.edit", r.Name, whereText(loc, from), prompt.Escape(diff))
	case "replace":
		what = loc.T("what.replace", r.Name, whereText(loc, from))
	case "revert":
		what = loc.T("what.revert", r.Name, whereText(loc, from), diff) // diff: when the previous value was replaced
	default:
		what = loc.T("what.remove", r.Name, whereText(loc, from))
	}
	return loc.T("q.manage", who, what, prompt.Escape(r.Reason))
}

// replaceOption is the answer that replaces a value and also gives the agent
// the permission to use it.
func replaceOption(loc i18n.Locale, sc grants.Scope) string {
	switch sc {
	case grants.ScopeOnce:
		return loc.T("opt.replace_once")
	case grants.ScopeSession:
		return loc.T("opt.replace_session", ttlText(grants.DefaultSessionTTL))
	default:
		return loc.T("opt.replace_project")
	}
}
