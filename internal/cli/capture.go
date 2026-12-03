package cli

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/grants"
	"github.com/qbitdevz/qbit-vault/internal/prompt"
	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

// manualEntry is the reason of a capture the user started themselves.
const manualEntry = "manual entry"

// manualReason is manualEntry as the dialog shows it, in loc.
func manualReason(loc i18n.Locale) string { return loc.T("reason.manual") }

// scopeOrder is the order scopes are offered in.
var scopeOrder = []grants.Scope{grants.ScopeOnce, grants.ScopeSession, grants.ScopeProject}

// grantRequest is the grant a set asks for. recordID is empty until the
// value is stored.
func (g *globals) grantRequest(name string, layer vault.Layer, recordID string, scope grants.Scope, ttl time.Duration, sensitive bool) grants.Request {
	req := grants.Request{Name: name, Layer: layer.Key(), RecordID: recordID, Scope: scope, TTL: ttl, Sensitive: sensitive}
	if scope != grants.ScopeProject {
		req.Session = g.Session
	} else if !layer.Project {
		req.ProjectRoot = g.repoRoot()
	}
	return req
}

// repoRoot is the canonical repository root of the working directory (the
// broker call's, else the process's), or "" outside a repository. A project
// grant of a global secret is bound to it.
func (g *globals) repoRoot() string {
	dir := g.cwd
	if dir == "" && g.broker {
		return "" // never the server process's own directory
	}
	if dir == "" {
		var err error
		if dir, err = getwd(); err != nil {
			return ""
		}
	}
	root, ok, err := vault.ProjectRoot(dir)
	if err != nil || !ok {
		return ""
	}
	return root
}

// allowedScopes keeps, in order, the scopes among want that a grant of name in
// layer may have (R-GRANT-02) for this session.
func (g *globals) allowedScopes(name string, layer vault.Layer, sensitive bool, want []grants.Scope) []grants.Scope {
	var out []grants.Scope
	for _, sc := range want {
		if grants.Validate(g.grantRequest(name, layer, "", sc, 0, sensitive)) == nil {
			out = append(out, sc)
		}
	}
	return out
}

// ttlText is d without the zero units Duration.String adds ("12h", not
// "12h0m0s").
func ttlText(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// agentScopes is what an agent's permission question offers: once, and
// always in this project where the record allows it. The session is offered
// only where "always in this project" is not (outside a repository): a
// restarted agent is a new session, so next to "always" it only kept asking
// again, but without it once is all that is left and every command asks.
func agentScopes(scopes []grants.Scope) []grants.Scope {
	if !slices.Contains(scopes, grants.ScopeProject) {
		return slices.Clone(scopes)
	}
	return slices.DeleteFunc(slices.Clone(scopes), func(s grants.Scope) bool { return s == grants.ScopeSession })
}

// scopeLabels describes scopes for a menu and returns the index preselected.
// A scope the user typed on their own command line (userChose) wins; else
// session when it is offered (set --grant only); else 0, once, the narrowest.
func scopeLabels(loc i18n.Locale, scopes []grants.Scope, proposed grants.Scope, userChose bool) ([]string, int) {
	opts := make([]string, len(scopes))
	at := map[grants.Scope]int{}
	for i, sc := range scopes {
		at[sc] = i
		switch sc {
		case grants.ScopeOnce:
			opts[i] = loc.T("scope.once")
		case grants.ScopeSession:
			opts[i] = loc.T("scope.session", ttlText(grants.DefaultSessionTTL))
		default:
			opts[i] = loc.T("scope.project")
		}
	}
	if i, ok := at[proposed]; ok && userChose {
		return opts, i
	}
	if i, ok := at[grants.ScopeSession]; ok {
		return opts, i
	}
	return opts, 0
}

// denyOption is the last choice of every permission question.
func denyOption(loc i18n.Locale) string { return loc.T("opt.deny") }

// allowQuestion is the permission question: who asks, the secrets (each with
// where it is saved), then the reason on a line of its own. The reason is the
// agent's: made one line so it cannot add a line of the question.
func allowQuestion(loc i18n.Locale, who string, names []string, reason string) string {
	return loc.T("q.allow", who, strings.Join(names, ", "), prompt.Escape(reason))
}

// allowText is one secret as the plain question names it: with where it is
// saved, and said to be already saved when the question names several.
func allowText(loc i18n.Locale, it allowItem) string {
	if it.saved {
		return loc.T("q.allow_saved", it.name, it.where)
	}
	return fmt.Sprintf("%s (%s)", it.name, it.where)
}

// allowQuestionOf is allowQuestion for items: the same facts the grid shows,
// from one source.
func allowQuestionOf(loc i18n.Locale, who string, items []allowItem, reason string) string {
	names := make([]string, len(items))
	for i, it := range items {
		names[i] = allowText(loc, it)
	}
	return allowQuestion(loc, who, names, reason)
}

// whereText is where a layer's secrets apply, in plain words.
func whereText(loc i18n.Locale, l vault.Layer) string {
	if l.Project {
		return loc.T("val.project", prompt.Escape(l.Label))
	}
	return loc.T("val.all_projects")
}

// layerOption is one answer of "Where should NAME be saved?".
func layerOption(loc i18n.Locale, l vault.Layer) string {
	if l.Project {
		return loc.T("opt.layer_project", l.Label)
	}
	return loc.T("opt.layer_all")
}

// layerOptions are the two answers, global first, for a request in project p.
func layerOptions(loc i18n.Locale, p vault.Layer) []string {
	return []string{layerOption(loc, vault.Global()), layerOption(loc, p)}
}

// layerRequest is how the prompt names the project of a layer: its label, or
// "" for the global layer.
func layerRequest(layer vault.Layer) string {
	if layer.Project {
		return layer.Label
	}
	return ""
}

// askValue asks for a masked value and checks it (R-CAP-04), then offers to
// drop pasted quotes or invisible characters (reviewValue). The caller wipes
// the returned bytes, the trimmed value. Blank and oversized input are usage
// errors; nothing has been written either way.
func askValue(ask prompt.Backend, loc i18n.Locale, req prompt.SecretRequest, hint string) ([]byte, error) {
	sec, err := ask.Secret(req)
	if err != nil {
		return nil, promptFail(err, hint)
	}
	raw := sec.Reveal()
	sec.Wipe()
	defer clear(raw)
	v := bytes.TrimSpace(raw)
	switch {
	case len(v) == 0:
		return nil, usageError{"empty value"}
	case len(v) > maxValueBytes:
		return nil, usageError{"value too large"}
	}
	reviewed, err := reviewValue(ask, loc, req.Name, v)
	if err != nil {
		return nil, promptFail(err, hint)
	}
	return reviewed, nil
}

// captureValue runs the interactive part of set on the prompt backend: the
// masked value then, when a grant was asked for, the scope. The caller wipes
// the returned bytes. Nothing has been written when it fails, so a cancel
// leaves the vault as it was (R-CAP-04).
//
// confirm, when set, is called with the value once it is typed and reviewed and
// before the scope question: an error (a declined warning is prompt.ErrCancelled)
// ends the capture like a cancelled dialog.
func (g *globals) captureValue(ask prompt.Backend, name string, layer vault.Layer, existing bool, flagScope grants.Scope, sensitive bool, confirm func(v []byte) error) ([]byte, grants.Scope, error) {
	loc := g.loc()
	raw, err := askValue(ask, loc, prompt.SecretRequest{
		Name: name, Reason: manualReason(loc), Host: "cli", Session: g.Session,
		Project: layerRequest(layer), Existing: existing,
	}, "use --stdin")
	if err != nil {
		return nil, "", err
	}
	if confirm != nil {
		if err := confirm(raw); err != nil {
			clear(raw)
			return nil, "", promptFail(err, "use --stdin")
		}
	}
	if flagScope == "" {
		return raw, "", nil
	}
	scopes := g.allowedScopes(name, layer, sensitive, scopeOrder)
	opts, def := scopeLabels(loc, scopes, flagScope, flagScope != "")
	opts = append(opts, loc.T("opt.save_only"))
	it := layerItem(loc, name, layer)
	grid := prompt.Grid{Rows: []prompt.Row{secretRow(loc, []allowItem{it}), savedInRow(loc, it.where, it.wide)}, Tail: loc.T("q.allow_now_tail")}
	i, err := prompt.ChooseGrid(ask, loc.T("q.allow_now", name, it.where), grid, opts, def)
	if err != nil {
		clear(raw)
		return nil, "", promptFail(err, "use --stdin")
	}
	if i >= len(scopes) {
		return raw, "", nil
	}
	return raw, scopes[i], nil
}

// allowItem is one secret of a permission question: its name, where it is
// saved in words, whether that is all projects, and whether it was already
// saved (said only when the question names several).
type allowItem struct {
	name, where string
	wide, saved bool
}

// layerItem is the secret name in layer l as a permission question names it.
func layerItem(loc i18n.Locale, name string, l vault.Layer) allowItem {
	return allowItem{name: name, where: whereText(loc, l), wide: !l.Project}
}

// savedInRow is the "Saved in" row of a layer: a project in blue, all
// projects in amber, always with its words.
func savedInRow(loc i18n.Locale, where string, wide bool) prompt.Row {
	m := prompt.MarkProject
	if wide {
		m = prompt.MarkWide
	}
	return prompt.Row{Label: loc.T("row.saved_in"), Value: where, Mark: m}
}

// secretRow is the emphasized row that names the secrets.
func secretRow(loc i18n.Locale, items []allowItem) prompt.Row {
	label, names := loc.T("row.secret"), make([]string, len(items))
	if len(items) > 1 {
		label = loc.T("row.secrets")
	}
	for i, it := range items {
		names[i] = it.name
		if it.saved {
			names[i] = loc.T("val.name_saved", it.name)
		}
	}
	return prompt.Row{Label: label, Value: strings.Join(names, ", "), Mark: prompt.MarkKey}
}

// allowGrid is allowQuestion as rows: who asks, the secrets, why and where
// they are saved (the layer of each when they differ). The reason is the
// agent's: the grid escapes it, so it stays in its own row.
func allowGrid(loc i18n.Locale, who string, items []allowItem, reason string) prompt.Grid {
	whoRow := prompt.Row{Label: loc.T("row.who"), Value: who}
	whyRow := prompt.Row{Label: loc.T("row.why"), Value: prompt.Escape(reason)}
	if len(items) == 0 {
		// Nothing to name: the rows that do not depend on the secrets, never
		// an index panic. Same rows, labels and escaping as below.
		return prompt.Grid{Rows: []prompt.Row{whoRow, whyRow}, Tail: loc.T("q.allow_tail")}
	}
	where, wide, same := items[0].where, false, true
	for _, it := range items {
		wide = wide || it.wide
		same = same && it.where == where
	}
	if !same {
		parts := make([]string, len(items))
		for i, it := range items {
			parts[i] = it.name + ": " + it.where
		}
		where = strings.Join(parts, "; ")
	}
	return prompt.Grid{
		Rows: []prompt.Row{
			whoRow,
			secretRow(loc, items),
			whyRow,
			savedInRow(loc, where, wide),
		},
		Tail: loc.T("q.allow_tail"),
	}
}
