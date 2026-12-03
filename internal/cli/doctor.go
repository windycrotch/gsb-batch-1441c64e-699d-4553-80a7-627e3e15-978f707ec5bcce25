package cli

import (
	"errors"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/qbitdevz/qbit-vault/internal/doctor"
	"github.com/qbitdevz/qbit-vault/internal/exitcode"
	"github.com/qbitdevz/qbit-vault/internal/hosts"
	"github.com/qbitdevz/qbit-vault/internal/hosts/claude"
	"github.com/qbitdevz/qbit-vault/internal/hosts/codex"
	"github.com/qbitdevz/qbit-vault/internal/hosts/pi"
	"github.com/qbitdevz/qbit-vault/internal/prompt"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

// hostRegistry returns the host adapters of this build: Claude Code, Codex and
// Pi (docs/ROADMAP.md 3.2, 3.3, 3.5). Tests replace it.
var hostRegistry = func(*globals) *hosts.Registry { return hosts.NewRegistry(claude.New(), codex.New(), pi.New()) }

// describePrompt names the prompt backend for doctor. Tests replace it.
var describePrompt = func(g *globals) (string, error) { return prompt.Describe(g.getenv) }

// hostEnv is what host adapters need to know about this machine: the vault
// home and the user's home directory (a path, never a value).
func (g *globals) hostEnv() hosts.Env {
	uh, _ := os.UserHomeDir()
	return hosts.Env{VaultHome: g.Home(), UserHome: uh}
}

// runDoctor builds the read-only report. The vault is opened the way
// `remote status` does it: no prompt, no unfinished rekey.
func (g *globals) runDoctor() doctor.Report {
	return doctor.Run(doctor.Inputs{
		Home:     g.Home(),
		Env:      g.hostEnv(),
		Registry: hostRegistry(g),
		Prompt:   func() (string, error) { return describePrompt(g) },
		// Leftover secret files of a crashed command (docs/STORAGE.md § run/).
		RunMaxAge: runSweepAge,
		Open: func() (doctor.Opened, error) {
			s, err := g.openSessionQuiet()
			switch {
			case err == nil:
				defer s.close()
				reset, gerr := s.v.ReadGrants(func([]byte) error { return nil })
				if gerr != nil {
					// An unreadable store is reported, not a reason to hide the rest.
					reset = true
				}
				usage, uerr := s.v.Usage()
				return doctor.Opened{
					Keychain: string(s.mode), GrantsReset: reset, UsageUnreadable: errors.Is(uerr, vault.ErrUsageUnreadable),
					UnusedDetail: g.unusedDetail(s, usage),
				}, nil
			case errors.Is(err, errSessionLocked):
				return doctor.Opened{}, doctor.ErrLocked
			default:
				return doctor.Opened{}, err
			}
		},
	})
}

// newDoctor is `doctor` (docs/CLI.md): a read-only health report, exit 0 when
// healthy and 1 when any check is not ok.
func newDoctor(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Read-only health report",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rep := g.runDoctor()
			out := cmd.OutOrStdout()
			if g.JSON {
				if err := writeJSON(out, rep); err != nil {
					return err
				}
			} else if err := rep.WriteHuman(out); err != nil {
				return err
			}
			if !rep.OK {
				return exitError{exitcode.Failure}
			}
			return nil
		},
	}
}

// maxUnusedNames is how many unused records doctor names before "and M more".
const maxUnusedNames = 10

// unusedDetail is the text of doctor's `unused` check: the records not used on
// this device for the threshold, by name and layer only. A vault that cannot be
// listed says nothing (the other checks already report it).
func (g *globals) unusedDetail(s *session, usage map[string]vault.Usage) string {
	days, invalid := vault.UnusedDays(g.getenv)
	loc := g.loc()
	var names []string
	if days > 0 {
		entries, err := s.v.ListAll()
		if err != nil {
			return ""
		}
		defer wipeEntries(entries)
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		for _, e := range entries {
			u, ok := usage[e.Record.ID]
			if unused, _, _ := vault.Unused(e, u, ok, clock(), days); unused {
				names = append(names, oneLine(e.Name)+" ("+layerLabel(e.Layer)+")")
			}
		}
	}
	var detail string
	switch {
	case days == 0:
		detail = loc.T("doctor.unused_off")
	case len(names) == 0:
		detail = loc.T("doctor.unused_none")
	default:
		shown := names[:min(len(names), maxUnusedNames)]
		list := strings.Join(shown, ", ")
		if more := len(names) - len(shown); more > 0 {
			list += ", " + loc.T("doctor.unused_more", more)
		}
		detail = loc.T("doctor.unused_some", len(names), days, list)
	}
	if invalid {
		detail += "; " + loc.T("doctor.unused_invalid", days)
	}
	return detail
}

// layerLabel is "global" or the label of the project layer, on one line.
func layerLabel(l vault.Layer) string {
	if l.Project {
		return oneLine(l.Label)
	}
	return "global"
}
