package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/qbitdevz/qbit-vault/internal/audit"
	"github.com/qbitdevz/qbit-vault/internal/prompt"
	"github.com/qbitdevz/qbit-vault/internal/refusal"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

type acceptOriginBody struct {
	OK            bool   `json:"ok"`
	Label         string `json:"label"`
	Root          string `json:"root"`
	Secrets       int    `json:"secrets"`
	GrantsDropped int    `json:"grants_dropped,omitempty"`
	// Remote is "synced" or "pending" when the vault syncs.
	Remote string `json:"remote,omitempty"`
}

// newAcceptOrigin confirms that the repository in DIR is still the project
// whose secrets a paused layer holds (docs/CLI.md, STORAGE.md § Layers). It
// is user-only: confirmed on the prompt backend, and refused as
// not_model_callable without one, because it decides whether the layer's
// secrets are used for whatever repository now sits in that folder. It drops
// the layer's grants, so it can only narrow access.
func newAcceptOrigin(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "accept-origin [DIR]",
		Short: "Accept the new origin of a repository whose project secrets are paused",
		Long: `Use the project secrets of a repository again after its origin remote changed.

A project layer is paused when it was saved for one origin remote and the
repository at its root now has another one (or none): its secrets do not
resolve, nothing is written into it, and its project grants do not apply.
If this is the same project (the remote was renamed or moved), accept-origin
stores the new origin and drops the layer's grants. You confirm in a dialog;
without one the command is refused. DIR defaults to the current directory.`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 1 {
				return usageError{"unexpected arguments"}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var dir string
			if len(args) == 1 {
				dir = args[0]
			} else {
				var err error
				if dir, err = getwd(); err != nil {
					return err
				}
			}
			root, ok, err := vault.ProjectRoot(dir)
			if err != nil {
				return mapErr(err, "")
			}
			if !ok {
				return mapErr(vault.ErrNoProject, "")
			}
			s, err := g.openSession()
			if err != nil {
				return err
			}
			defer s.close()
			info, err := s.v.PausedInfo(dir)
			if errors.Is(err, vault.ErrNotPaused) {
				if !hasProjectLayer(s, dir) {
					return usageError{"no project secrets for this repository"}
				}
				return usageError{"the project secrets of this repository are not paused"}
			}
			if err != nil {
				return mapErr(err, "")
			}
			ask, err := g.backend()
			if err != nil {
				return refusal.New(refusal.NotModelCallable, "")
			}
			to := info.To
			if to == "" {
				to = "(none)"
			}
			yes, err := ask.Confirm(g.loc().T("q.accept_origin", root, oneLine(to), oneLine(info.Label), oneLine(info.From)))
			switch {
			case errors.Is(err, prompt.ErrUnavailable):
				return refusal.New(refusal.NotModelCallable, "")
			case err != nil:
				return mapErr(err, "")
			case !yes:
				return errCancelled
			}
			info, res, err := s.v.AcceptOriginWithGrants(dir, info.To, newGrantsEditor())
			switch {
			case errors.Is(err, vault.ErrNotFound):
				return usageError{"no project secrets for this repository"}
			case errors.Is(err, vault.ErrOriginChanged):
				return usageError{"the origin of this repository changed while you were asked; run it again"}
			case errors.Is(err, vault.ErrNotPaused):
				return usageError{"the project secrets of this repository are not paused"}
			case err != nil:
				return mapErr(err, "")
			}
			g.noteGrantsReset(cmd.ErrOrStderr(), res.Reset)
			g.record(cmd.ErrOrStderr(), audit.Record{Event: audit.EventRelink, Layer: "project:" + root, Detail: "origin accepted"})
			remoteState := g.pushAfterCmd(cmd, s)
			if g.JSON {
				return writeJSON(cmd.OutOrStdout(), acceptOriginBody{OK: true, Label: info.Label, Root: root, Secrets: info.Secrets, GrantsDropped: res.Changed, Remote: remoteState})
			}
			text := fmt.Sprintf("accepted the new origin for %s (%d %s)", oneLine(info.Label), info.Secrets, plural(info.Secrets, "secret", "secrets"))
			if res.Changed > 0 {
				text += fmt.Sprintf(", %d %s dropped", res.Changed, plural(res.Changed, "grant", "grants"))
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), text)
			return err
		},
	}
}

// hasProjectLayer reports whether the repository of dir has any project
// layer entries stored.
func hasProjectLayer(s *session, dir string) bool {
	es, err := s.v.List(dir)
	if err != nil {
		return false
	}
	defer wipeEntries(es)
	for _, e := range es {
		if e.Layer.Project {
			return true
		}
	}
	return false
}
