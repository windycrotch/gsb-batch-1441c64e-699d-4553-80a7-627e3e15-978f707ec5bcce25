package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/qbitdevz/qbit-vault/internal/audit"
	"github.com/qbitdevz/qbit-vault/internal/broker"
	"github.com/qbitdevz/qbit-vault/internal/grants"
	"github.com/qbitdevz/qbit-vault/internal/prompt"
	"github.com/qbitdevz/qbit-vault/internal/refusal"
	"github.com/qbitdevz/qbit-vault/internal/secret"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

const msgNoPrompt = "Nobody can answer here (no terminal or desktop session). Run it from a terminal."

// gaveUp reports a prompt the user cancelled, let time out or answered no.
func gaveUp(err error) bool {
	var ce codedError
	return errors.Is(err, prompt.ErrCancelled) || errors.Is(err, prompt.ErrTimeout) ||
		(errors.As(err, &ce) && ce.code == "cancelled")
}

// asked is one field of a request and where it stands before the prompt.
type asked struct {
	f         broker.Field
	exists    bool
	layer     vault.Layer
	recordID  string
	sensitive bool
	layers    []string // layer keys the value lives in or could be saved in
	value     []byte
}

// Request is CONTRACT.md § request (R-API-02, R-CAP-02..05, R-CAP-08/09):
// one out-of-band prompt for every field. Fields whose name does not resolve
// from cwd get a box (masked for secret, visible for text) after one layer
// question; then one scope menu covers all of them, offering only scopes
// every field allows. It is all-or-nothing: nothing is stored or granted
// unless the user completes every step. The response is the same whether a
// value existed, so the model cannot enumerate the vault. A decline or
// cancel starts the cooldown of every name in the request, for the session
// and, briefly, for every session in the layers it could live in.
func (b *cliBackend) Request(ctx context.Context, e broker.Envelope, r broker.RequestRequest) (broker.RequestResponse, error) {
	g := b.bound(e)
	g.ctx = ctx
	g.unlock = agentUnlock{layer: r.SuggestedLayer}
	loc := g.loc()
	for _, f := range r.Fields {
		g.unlock.names = append(g.unlock.names, f.Name)
	}
	s, err := g.openSession()
	if err != nil {
		return broker.RequestResponse{}, asRefusal(err)
	}
	defer s.close()
	cmd := quiet()

	// Refused before any name is resolved, so the answer cannot tell whether
	// a name exists (R-API-02).
	proj, perr := vault.ProjectLayer(e.Cwd)
	inProject := perr == nil
	if perr != nil && !errors.Is(perr, vault.ErrNoProject) {
		return broker.RequestResponse{}, asRefusal(mapErr(perr, ""))
	}
	if r.SuggestedLayer == "project" && !inProject {
		return broker.RequestResponse{}, refusal.New(refusal.NoProject, "")
	}

	// A new value would be offered the project layer: while it is paused
	// (its repository changed) nothing is asked, so no value is typed for a
	// layer that refuses it. Names already stored resolve as usual.
	if inProject {
		for _, f := range r.Fields {
			rec, _, rerr := s.v.Resolve(f.Name, e.Cwd)
			if rerr == nil {
				rec.Value.Wipe()
			}
			if errors.Is(rerr, vault.ErrNotFound) || r.SuggestedLayer == "project" {
				if err := pausedLayer(s.v, proj, f.Name); err != nil {
					return broker.RequestResponse{}, asRefusal(err)
				}
				break
			}
		}
	}

	fields := make([]*asked, len(r.Fields))
	var fresh []*asked
	for i, f := range r.Fields {
		a := &asked{f: f}
		rec, l, rerr := s.v.Resolve(f.Name, e.Cwd)
		switch {
		case rerr == nil:
			rec.Value.Wipe()
			a.exists, a.layer, a.recordID, a.sensitive = true, l, rec.ID, rec.Sensitive
			a.layers = []string{l.Key()}
		case errors.Is(rerr, vault.ErrNotFound):
			fresh = append(fresh, a)
			a.layers = []string{vault.Global().Key()}
			if inProject {
				a.layers = append(a.layers, proj.Key())
			}
		default:
			return broker.RequestResponse{}, asRefusal(mapErr(rerr, f.Name))
		}
		on, err := g.coolingDownIn(s, f.Name, a.layers)
		if err != nil {
			return broker.RequestResponse{}, asRefusal(err)
		}
		if on {
			return broker.RequestResponse{}, refusal.New(refusal.RateLimited, f.Name)
		}
		fields[i] = a
	}
	defer func() {
		for _, a := range fields {
			clear(a.value)
		}
	}()
	ask, err := g.backend()
	if err != nil {
		return broker.RequestResponse{}, refusal.New(refusal.Internal, "").WithMessage(msgNoPrompt)
	}
	// One dialog at a time across the calls of this server. No vault or
	// grants lock is held here: each mutation below takes its own.
	release, err := g.takeDialogTurn()
	if err != nil {
		return broker.RequestResponse{}, err
	}
	defer release()
	declined := func(outcome string) error {
		for _, a := range fields {
			g.coolDownIn(s, a.f.Name, a.layers)
		}
		g.record(io.Discard, audit.Record{Event: audit.EventPrompt, Names: namesOf(fields), Outcome: outcome})
		return refusal.New(refusal.UserDeclined, firstName(fields))
	}
	fail := func(err error) error {
		switch {
		case g.callGone():
			return errCallCancelled()
		case gaveUp(err):
			return declined("cancelled")
		case errors.Is(err, prompt.ErrUnavailable):
			return refusal.New(refusal.Internal, "").WithMessage(msgNoPrompt)
		}
		return asRefusal(err)
	}

	// The layer of the new values, asked once.
	layer := vault.Global()
	if len(fresh) > 0 && inProject {
		def := 0
		if r.SuggestedLayer == "project" {
			def = 1
		}
		i, err := ask.Choose(loc.T("q.where_saved", strings.Join(namesOf(fresh), ", ")), layerOptions(loc, proj), def)
		if err != nil {
			return broker.RequestResponse{}, fail(err)
		}
		if i == 1 {
			layer = proj
		}
	}
	var stored []string
	for _, a := range fields {
		if a.exists {
			stored = append(stored, a.f.Name)
		}
	}
	reqs := make([]prompt.SecretRequest, len(fresh))
	for i, a := range fresh {
		a.layer = layer
		reqs[i] = prompt.SecretRequest{Name: a.f.Name, Reason: r.Reason, Host: hostOf(e.Session), Session: e.Session,
			Project: layerRequest(layer), Label: a.f.Label, Visible: a.f.Kind == "text",
			Description: a.f.Description, Stored: stored}
		if len(fresh) > 1 {
			reqs[i].Field, reqs[i].Fields = i+1, len(fresh)
		}
	}
	// One form where the backend has one (R-CAP-08), else one box per field.
	var secs []secret.Secret
	if fm, ok := ask.(prompt.Former); ok && len(fresh) > 1 {
		var ferr error
		if secs, ferr = fm.Form(reqs); ferr != nil && !errors.Is(ferr, prompt.ErrNoForm) {
			return broker.RequestResponse{}, fail(ferr)
		}
		defer func() {
			for _, s := range secs {
				s.Wipe()
			}
		}()
	}
	for i, a := range fresh {
		var sec secret.Secret
		if secs != nil {
			sec = secs[i]
		} else {
			var err error
			if sec, err = ask.Secret(reqs[i]); err != nil {
				return broker.RequestResponse{}, fail(err)
			}
		}
		raw := sec.Reveal()
		sec.Wipe()
		a.value = bytes.Clone(bytes.TrimSpace(raw))
		clear(raw)
		switch {
		case len(a.value) == 0:
			return broker.RequestResponse{}, refusal.New(refusal.Internal, "").WithMessage("empty value")
		case len(a.value) > maxValueBytes:
			return broker.RequestResponse{}, refusal.New(refusal.Internal, "").WithMessage("value too large")
		}
		reviewed, err := reviewValue(ask, loc, a.f.Name, a.value)
		clear(a.value)
		if err != nil {
			return broker.RequestResponse{}, fail(err)
		}
		a.value = reviewed
	}

	// The same value twice, or the value of another secret of the layer: one
	// question for the whole form, after every box and before anything is
	// stored. Declining is declining the capture, with the usual cooldown.
	typed := make([]typedValue, len(fresh))
	for i, a := range fresh {
		typed[i] = typedValue{name: a.f.Name, layer: layer, value: a.value}
	}
	found, ferr := s.sameValues(typed)
	if ferr != nil {
		return broker.RequestResponse{}, asRefusal(mapErr(ferr, ""))
	}
	if err := confirmSameValues(ask, loc, found); err != nil {
		return broker.RequestResponse{}, fail(err)
	}

	// One scope for all: only those every field allows.
	scopes := scopeOrder
	for _, a := range fields {
		scopes = intersect(scopes, g.allowedScopes(a.f.Name, a.layer, a.sensitive, scopeOrder))
	}
	if len(scopes) == 0 {
		return broker.RequestResponse{}, refusal.New(refusal.ScopeNotAllowed, firstName(fields))
	}
	// suggested_scope is a hint only: the question preselects once.
	scopes = agentScopes(scopes)
	if len(scopes) == 0 {
		return broker.RequestResponse{}, refusal.New(refusal.ScopeNotAllowed, firstName(fields))
	}
	opts, def := scopeLabels(loc, scopes, grants.ScopeOnce, true) // once preselected, even next to session
	items := make([]allowItem, 0, len(fields))
	for _, a := range fields {
		it := layerItem(loc, a.f.Name, a.layer)
		if a.exists && len(fields) > 1 {
			it.saved = true
		}
		items = append(items, it)
	}
	requester := prompt.RequesterIn(loc, hostOf(e.Session), "")
	i, err := prompt.ChooseGrid(ask, allowQuestionOf(loc, requester, items, r.Reason), allowGrid(loc, requester, items, r.Reason), append(opts, denyOption(loc)), def)
	if err != nil {
		return broker.RequestResponse{}, fail(err)
	}
	if g.callGone() {
		// The client cancelled as the user answered: nothing is stored or granted.
		return broker.RequestResponse{}, errCallCancelled()
	}
	if i >= len(scopes) {
		return broker.RequestResponse{}, declined("denied")
	}
	scope := scopes[i]

	if len(fresh) > 0 {
		names := namesOf(fresh)
		recs := make(map[string]vault.Record, len(fresh))
		for _, a := range fresh {
			recs[a.f.Name] = vault.Record{Value: secret.New(a.f.Name, a.value), Kind: a.f.Kind, Description: a.f.Description}
		}
		err := s.v.PutMissing(layer, names, recs)
		for _, rec := range recs {
			rec.Value.Wipe()
		}
		var exists vault.ExistsError
		if errors.As(err, &exists) {
			// A `set` stored it while the user was answering: it wins.
			return broker.RequestResponse{}, refusal.New(refusal.Internal, "").
				WithMessage(exists.Name + " changed while it was being asked; ask again").WithRetryable(true)
		}
		if err != nil {
			return broker.RequestResponse{}, asRefusal(mapErr(err, ""))
		}
		for _, a := range fresh {
			rec, _, err := s.v.Resolve(a.f.Name, e.Cwd)
			if err != nil {
				return broker.RequestResponse{}, asRefusal(mapErr(err, a.f.Name))
			}
			rec.Value.Wipe()
			a.recordID = rec.ID
		}
		g.record(io.Discard, audit.Record{Event: audit.EventCapture, Names: names, Layer: auditLayer(layer), By: "agent", Reason: r.Reason})
	}

	out := broker.RequestResponse{OK: true}
	for _, a := range fields {
		req := g.grantRequest(a.f.Name, a.layer, a.recordID, scope, 0, a.sensitive)
		hash, err := g.promptToken(cmd, s, req)
		if err != nil {
			return broker.RequestResponse{}, asRefusal(err)
		}
		gr, err := g.create(cmd, s, req, hash)
		if err != nil {
			return broker.RequestResponse{}, asRefusal(err)
		}
		if len(out.Refs) == 0 {
			out.Grant = broker.GrantInfo{Scope: string(gr.Scope), ExpiresAt: expiryText(gr.ExpiresAt)}
		}
		out.Refs = append(out.Refs, broker.Ref{Name: a.f.Name, Ref: "secret://" + a.f.Name, Layer: layerName(a.layer)})
	}
	g.record(io.Discard, audit.Record{Event: audit.EventPrompt, Names: namesOf(fields), Scope: string(scope), Outcome: "issued"})
	if r.Single {
		out.Ref, out.Layer = out.Refs[0].Ref, out.Refs[0].Layer
	}
	return out, nil
}

func namesOf(as []*asked) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.f.Name
	}
	return out
}

func firstName(as []*asked) string {
	if len(as) == 1 {
		return as[0].f.Name
	}
	return ""
}

// intersect keeps the scopes of a that are also in b, in a's order.
func intersect(a, b []grants.Scope) []grants.Scope {
	var out []grants.Scope
	for _, x := range a {
		for _, y := range b {
			if x == y {
				out = append(out, x)
				break
			}
		}
	}
	return out
}
