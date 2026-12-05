package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/omriariav/amq-squad/v3/internal/amqexport"
	"github.com/omriariav/amq-squad/v3/internal/catalog"
	"github.com/omriariav/amq-squad/v3/internal/grants"
	"github.com/omriariav/amq-squad/v3/internal/migrate"
	"github.com/omriariav/amq-squad/v3/internal/role"
	"github.com/omriariav/amq-squad/v3/internal/team"
	"github.com/omriariav/amq-squad/v3/internal/yamlsub"
)

const exportUsage = `amq-squad export - convert squad.yaml to an AMQ launch declaration (one shot)

Usage:
  amq-squad export [--project DIR] [--write]

export reads <project>/squad.yaml as amq-squad resolves it (defaults applied, a
seat's role defaulting to its handle) and the role text of each seat, and maps
them to what plain "amq setup" and "amq launch" read:
  .amq/launch.json                   the AMQ launch declaration, one seat per squad.yaml seat
  .amq/roles/<name>.json             one AMQ role per squad role and command; a role whose
                                     seats differ in runtime, model or effort gets
                                     <role>-<handle>.json per seat
  .agents/skills/squad-<role>/SKILL.md   the role's text, as a skill the role file names
  .claude/skills/squad-<role>        a relative symlink to it, for a role a claude seat
                                     holds (.grok/skills for grok)
Without --write it changes nothing and prints the report and every file with its
content. With --write it writes them (files 0644, directories 0755). It never
overwrites: before writing anything it refuses with export_target_exists, naming
every target that exists, with export_name_collision when two sources give
one role file name, and with export_effort_invalid for a seat effort AMQ's
adapter refuses. The report names every squad.yaml key and seat setting AMQ has
no place for (the lead, the grant keys, worktrees, tool profiles, a pi seat's
model). Team rules and briefs are not converted. Everything it prints passes the
credential redaction; output that would change there is refused with
export_refused_credential.

Flags:
  --project DIR   the repository root that holds squad.yaml (default: the current directory)
  --write         write the files (default: a dry run)

Exit codes: 0 success, 1 a refusal or usage error, 2 a system error,
export_squad_missing or export_refused_credential, 3 a write that stopped part
way (the files written stay).

Examples:
  amq-squad export
  amq-squad export --project ~/Code/app --write
`

// runExport is `amq-squad export`: the one-shot converter from squad.yaml to
// AMQ's launch declaration, role files and role skills. Like migrate it is
// one output funnel: everything it would print, on stdout or as the error the
// CLI renders, passes migrate.UnsafeText once here (the files it writes were
// checked before the write).
func runExport(args []string) (result error) {
	defer func() {
		if recover() != nil {
			result = &codedExitError{code: ExitSystem, msg: "export: internal error"}
		}
	}()
	var out strings.Builder
	err := exportRun(args, &out)
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	if migrate.UnsafeText(out.String()) || migrate.UnsafeText(errText) {
		return &codedExitError{code: ExitSystem, msg: amqexport.CodeCredential + ": the output"}
	}
	fmt.Print(out.String())
	return err
}

func exportRun(args []string, out *strings.Builder) error {
	fset := flag.NewFlagSet("export", flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	project := fset.String("project", "", "the repository root that holds squad.yaml (default: the current directory)")
	write := fset.Bool("write", false, "write the files (default: a dry run)")
	fset.Usage = func() {}
	if err := parseFlags(fset, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, exportUsage)
		}
		return err
	}
	if fset.NArg() > 0 {
		return usageErrorf("export takes no positional arguments")
	}
	dir := *project
	if dir == "" {
		dir = "."
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	in, err := exportInput(dir)
	if err != nil {
		return exportError(err)
	}
	plan, err := amqexport.Build(in)
	if err != nil {
		return exportError(err)
	}
	if err := exportCheckTargets(dir, plan.Targets()); err != nil {
		return exportError(err)
	}
	// every byte it would write or print is checked before the first write
	var unsafe []string
	for _, id := range slices.Sorted(maps.Keys(in.Roles)) {
		if r := in.Roles[id]; migrate.UnsafeText(r.Text) || migrate.UnsafeText(r.Label) {
			if migrate.UnsafeText(id) {
				id = "a role" // the id is printed only when it is safe to print
			}
			unsafe = append(unsafe, id)
		}
	}
	if len(unsafe) > 0 {
		r := &amqexport.Refusal{Code: amqexport.CodeCredential, Detail: "a role's text holds a value the credential redaction would change. Nothing was written", Items: unsafe}
		return &codedExitError{code: ExitSystem, msg: r.Error()}
	}
	report := plan.Report(dir, *write, !*write)
	if migrate.UnsafeText(report) {
		return &codedExitError{code: ExitSystem, msg: amqexport.CodeCredential + ": the output"}
	}
	if *write {
		if done, err := exportWrite(dir, plan.Files); err != nil {
			if len(done) == 0 {
				return fmt.Errorf("export: no file was written: %w", err)
			}
			fmt.Fprintf(out, "amq-squad export: --write stopped after %d of %d; the files below were written and stay.\n", len(done), len(plan.Files))
			for _, f := range done {
				fmt.Fprintf(out, "  done: %s\n", f)
			}
			return &PartialError{Message: "export: " + err.Error() + "; " + exportRerun, Cause: err}
		}
	}
	out.WriteString(report)
	return nil
}

// exportRerun is what a partial --write leaves the caller to do: export never
// overwrites, so the files already written must go before it runs again.
const exportRerun = "a rerun refuses with export_target_exists for the files written; delete the files listed as done, then run export again"

// exportInput reads squad.yaml (against the owner grant, as team.LoadSquad
// does), the keys it sets and the text of every role a seat holds.
func exportInput(dir string) (amqexport.Input, error) {
	src := team.SquadPath(dir)
	raw, err := os.ReadFile(src)
	if errors.Is(err, fs.ErrNotExist) {
		return amqexport.Input{}, &amqexport.Refusal{Code: amqexport.CodeSquadMissing, Detail: "no squad.yaml at " + src + "; export converts an existing squad"}
	}
	if err != nil {
		return amqexport.Input{}, err
	}
	owner, err := grants.LoadFrom(grants.OwnerPath(), "")
	if err != nil {
		return amqexport.Input{}, err
	}
	squad, err := team.ParseSquad(string(raw), src, owner.Grants)
	if err != nil {
		return amqexport.Input{}, &amqexport.Refusal{Code: amqexport.CodeSquadInvalid, Detail: err.Error()}
	}
	entries, err := yamlsub.Split(string(raw), src, true)
	if err != nil {
		return amqexport.Input{}, &amqexport.Refusal{Code: amqexport.CodeSquadInvalid, Detail: err.Error()}
	}
	in := amqexport.Input{Squad: squad, Roles: map[string]amqexport.RoleText{}}
	for _, e := range entries {
		in.Keys = append(in.Keys, e.Key)
	}
	for _, s := range squad.Resolved() {
		if _, done := in.Roles[s.Role]; done {
			continue
		}
		if r, ok, err := exportRoleText(dir, s.Role); err != nil {
			return in, err
		} else if ok {
			in.Roles[s.Role] = r
		}
	}
	return in, nil
}

// exportRoleText is the text a seat of role id gets today (roleText): the
// staged custom role without its frontmatter, else the catalog role's.
func exportRoleText(dir, id string) (amqexport.RoleText, bool, error) {
	p := team.CustomRolePath(dir, id)
	raw, err := os.ReadFile(p)
	if err == nil {
		label := id
		if d, perr := role.ParseDocument(string(raw), p); perr == nil && strings.TrimSpace(d.Label) != "" {
			label = d.Label
		}
		return amqexport.RoleText{Label: label, Text: amqexport.StripFrontmatter(string(raw))}, true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return amqexport.RoleText{}, false, err
	}
	r := catalog.Lookup(id)
	if r == nil {
		return amqexport.RoleText{}, false, nil
	}
	return amqexport.RoleText{Label: r.Label, Text: fmt.Sprintf("# %s\n\n%s\n\n%s\n", r.Label, r.Profile, r.Description)}, true, nil
}

// exportCheckTargets refuses, before anything is written, every target that
// exists and every directory on the way to one that is a symlink or not a
// directory.
func exportCheckTargets(dir string, targets []string) error {
	var exists, blocked []string
	seen := map[string]bool{}
	for _, rel := range targets {
		for parent := path.Dir(rel); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				continue
			}
			seen[parent] = true
			if fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(parent))); err == nil && !fi.IsDir() {
				blocked = append(blocked, parent)
			}
		}
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil {
			exists = append(exists, rel)
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return err
		}
	}
	if len(exists) > 0 {
		return &amqexport.Refusal{Code: amqexport.CodeTargetExists, Detail: "export never overwrites; move these away or remove them, then run it again. Nothing was written", Items: exists}
	}
	if len(blocked) > 0 {
		return &amqexport.Refusal{Code: amqexport.CodePathBlocked, Detail: "a directory on the way to a target is a symlink or a file. Nothing was written", Items: blocked}
	}
	return nil
}

// exportWrite writes the files in order, each only when absent (O_EXCL, and a
// symlink fails on an existing path). It returns the paths written so far; a
// failure stops there and nothing written is undone.
func exportWrite(dir string, files []amqexport.File) ([]string, error) {
	var done []string
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f.Rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return done, err
		}
		if f.Link != "" {
			if err := os.Symlink(f.Link, p); err != nil {
				return done, err
			}
			done = append(done, f.Rel)
			continue
		}
		h, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.Mode)
		if err != nil {
			return done, err
		}
		done = append(done, f.Rel)
		_, werr := h.Write(f.Content)
		if werr == nil {
			werr = h.Chmod(f.Mode)
		}
		if cerr := h.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return done, werr
		}
	}
	return done, nil
}

// exportError makes an export refusal a user error (exit 1), except
// export_squad_missing: a project without squad.yaml is state the caller cannot
// change by changing arguments, a system error (exit 2) as in the other verbs.
func exportError(err error) error {
	var r *amqexport.Refusal
	if errors.As(err, &r) {
		if r.Code == amqexport.CodeSquadMissing {
			return &codedExitError{code: ExitSystem, msg: r.Error()}
		}
		return UsageError(r.Error())
	}
	return err
}
