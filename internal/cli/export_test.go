package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const exportSquad = `schema: 1
session: feature-x
lead: lead
mode: manual
defaults:
  runtime: codex
  model: gpt-5.5
  effort: medium
seats:
  - handle: lead
    role: cto
    runtime: claude
    model: opus
    effort: high
  - handle: dev-a
    role: senior-dev
    effort: high
    worktree: ../dev-a
  - handle: dev-b
    role: senior-dev
    model: gpt-5.6-sol
  - handle: qa-1
    role: qa
  - handle: qa-2
    role: qa
  - handle: scout
    role: field-notes
    runtime: pi
    model: anthropic/claude-sonnet-4-5
`

const exportFieldNotes = `---
id: field-notes
label: Field Notes Researcher
---

# Field Notes Researcher

Write what you find to notes/.
`

func exportProject(t *testing.T, squad string, staged map[string]string) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	writeTestFile(t, filepath.Join(project, "squad.yaml"), squad)
	for id, text := range staged {
		writeTestFile(t, filepath.Join(project, ".amq-squad", "roles", id+".md"), text)
	}
	return project
}

func writeTestFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exportRole(command, roleID string) string {
	v := "Use the squad-" + roleID + " skill for this seat."
	sum := sha256.Sum256([]byte(v))
	return "{\n  \"schema\": 1,\n  \"command\": [\n" + command + "\n  ],\n  \"resume_policy\": \"resume\",\n" +
		"  \"initial_input\": {\n    \"kind\": \"argument\",\n    \"value\": \"" + v + "\",\n    \"sha256\": \"sha256:" + hex.EncodeToString(sum[:]) + "\"\n  }\n}\n"
}

// The export verb on one squad: a claude seat, two codex seats of one role
// that differ (one role file each), two seats of one role that agree (one
// shared file), a pi seat whose model is dropped and a staged custom role. A
// dry run prints every file and writes nothing; --write writes exactly them.
func TestExportVerb(t *testing.T) {
	project := exportProject(t, exportSquad, map[string]string{"field-notes": exportFieldNotes})
	want := map[string]string{
		".amq/launch.json": `{
  "schema": 1,
  "default_session": "feature-x",
  "agents": [
    {
      "handle": "lead",
      "role": "cto"
    },
    {
      "handle": "dev-a",
      "role": "senior-dev-dev-a"
    },
    {
      "handle": "dev-b",
      "role": "senior-dev-dev-b"
    },
    {
      "handle": "qa-1",
      "role": "qa"
    },
    {
      "handle": "qa-2",
      "role": "qa"
    },
    {
      "handle": "scout",
      "role": "field-notes"
    }
  ],
  "layout": {
    "type": "columns"
  }
}
`,
		".amq/roles/cto.json":              exportRole(`    "claude",`+"\n"+`    "--model",`+"\n"+`    "opus",`+"\n"+`    "--effort",`+"\n"+`    "high"`, "cto"),
		".amq/roles/senior-dev-dev-a.json": exportRole(`    "codex",`+"\n"+`    "--model",`+"\n"+`    "gpt-5.5",`+"\n"+`    "-c",`+"\n"+`    "model_reasoning_effort=high"`, "senior-dev"),
		".amq/roles/senior-dev-dev-b.json": exportRole(`    "codex",`+"\n"+`    "--model",`+"\n"+`    "gpt-5.6-sol",`+"\n"+`    "-c",`+"\n"+`    "model_reasoning_effort=medium"`, "senior-dev"),
		".amq/roles/qa.json":               exportRole(`    "codex",`+"\n"+`    "--model",`+"\n"+`    "gpt-5.5",`+"\n"+`    "-c",`+"\n"+`    "model_reasoning_effort=medium"`, "qa"),
		".amq/roles/field-notes.json":      exportRole(`    "pi"`, "field-notes"),
		".agents/skills/squad-field-notes/SKILL.md": `---
name: squad-field-notes
description: "Field Notes Researcher - the seat role converted from amq-squad"
---

# Field Notes Researcher

Write what you find to notes/.
`,
	}
	out, _, err := captureOutput(t, func() error { return runExport([]string{"--project", project}) })
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	for rel, body := range want {
		if !strings.Contains(out, "--- "+rel+"\n"+body) {
			t.Errorf("the dry run does not print %s as\n%s", rel, body)
		}
	}
	for _, line := range []string{
		"seat scout (pi): model anthropic/claude-sonnet-4-5 dropped (AMQ's pi adapter admits no argument)",
		"lead: AMQ gives a role no meaning and has no lead",
		"mode: an amq-squad grant narrowing; AMQ has no grant",
		"seats[].worktree (dev-a): AMQ launches every seat in the project",
		".claude/skills/squad-cto -> ../../.agents/skills/squad-cto (symlink)",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("the dry run report lacks %q", line)
		}
	}
	for _, d := range []string{".amq", ".agents", ".claude"} {
		if _, err := os.Lstat(filepath.Join(project, d)); err == nil {
			t.Fatalf("a dry run wrote %s", d)
		}
	}

	if out, _, err := captureOutput(t, func() error { return runExport([]string{"--project", project, "--write"}) }); err != nil {
		t.Fatalf("--write: %v\n%s", err, out)
	}
	for rel, body := range want {
		p := filepath.Join(project, filepath.FromSlash(rel))
		got, err := os.ReadFile(p)
		if err != nil || string(got) != body {
			t.Errorf("%s: %v\ngot:\n%s\nwant:\n%s", rel, err, got, body)
		}
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o644 {
			t.Errorf("%s: mode %v, %v", rel, fi.Mode().Perm(), err)
		}
	}
	if _, err := os.Stat(filepath.Join(project, ".amq", "roles", "senior-dev.json")); err == nil {
		t.Error("a role whose seats differ also got a shared role file")
	}
	if link, err := os.Readlink(filepath.Join(project, ".claude", "skills", "squad-cto")); err != nil || link != "../../.agents/skills/squad-cto" {
		t.Errorf("claude skill link: %q %v", link, err)
	}
	if got, err := os.ReadFile(filepath.Join(project, ".claude", "skills", "squad-cto", "SKILL.md")); err != nil || !strings.HasPrefix(string(got), "---\nname: squad-cto\n") {
		t.Errorf("the claude link does not reach the skill: %v %s", err, got)
	}
	if _, err := os.Lstat(filepath.Join(project, ".claude", "skills", "squad-qa")); err == nil {
		t.Error("a role no claude seat holds got a claude link")
	}
}

// Every refusal names its code and writes nothing. A missing squad.yaml is
// project state (exit 2); every other refusal is a user error (exit 1).
func TestExportRefusals(t *testing.T) {
	collision := "schema: 1\nseats:\n  - handle: api\n    role: review\n    runtime: claude\n  - handle: web\n    role: review\n    runtime: codex\n  - handle: other\n    role: review-api\n    runtime: claude\n"
	staged := map[string]string{"review": "# Review\n\nReview.\n", "review-api": "# Review API\n\nReview the API.\n"}
	var outside string // the directory a symlinked .amq points to, outside the project
	for _, tc := range []struct {
		name, want string
		exit       int
		setup      func(t *testing.T) string
	}{
		{"name collision", "export_name_collision: two sources give one role file name; rename a role in squad.yaml [.amq/roles/review-api.json from role review for seat api and from role review-api]", ExitUser,
			func(t *testing.T) string { return exportProject(t, collision, staged) }},
		{"target exists", "export_target_exists: export never overwrites; move these away or remove them, then run it again. Nothing was written [.amq/roles/qa.json; .claude/skills/squad-cto]", ExitUser,
			func(t *testing.T) string {
				p := exportProject(t, exportSquad, map[string]string{"field-notes": exportFieldNotes})
				writeTestFile(t, filepath.Join(p, ".amq", "roles", "qa.json"), "{}\n")
				writeTestFile(t, filepath.Join(p, ".claude", "skills", "squad-cto"), "")
				return p
			}},
		{"missing squad.yaml", "export_squad_missing: no squad.yaml at ", ExitSystem,
			func(t *testing.T) string { t.Setenv("HOME", t.TempDir()); return t.TempDir() }},
		{"invalid squad.yaml", "export_squad_invalid: ", ExitUser,
			func(t *testing.T) string { return exportProject(t, "schema: 1\nseats: []\n", nil) }},
		// Pre-merge review: an effort AMQ's adapter refuses was exported, and
		// amq setup and amq launch then refused the role file.
		{"effort AMQ refuses", `export_effort_invalid: AMQ's adapter refuses a seat's effort; set one it accepts in squad.yaml [seat api (claude) effort "minimal", accepted: low, medium, high, xhigh, max]`, ExitUser,
			func(t *testing.T) string {
				return exportProject(t, "schema: 1\nseats:\n  - handle: api\n    role: cto\n    runtime: claude\n    effort: minimal\n", nil)
			}},
		{"symlinked .amq", "export_path_blocked: a directory on the way to a target is a symlink or a file. Nothing was written [.amq]", ExitUser,
			func(t *testing.T) string {
				p := exportProject(t, exportSquad, map[string]string{"field-notes": exportFieldNotes})
				outside = t.TempDir()
				if err := os.Symlink(outside, filepath.Join(p, ".amq")); err != nil {
					t.Fatal(err)
				}
				return p
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside = ""
			project := tc.setup(t)
			before := exportTree(t, project)
			out, _, err := captureOutput(t, func() error { return runExport([]string{"--project", project, "--write"}) })
			if err == nil || ExitCode(err) != tc.exit || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("got %v (exit %d), want exit %d and prefix %q\n%s", err, ExitCode(err), tc.exit, tc.want, out)
			}
			if after := exportTree(t, project); !slices.Equal(before, after) {
				t.Fatalf("a refusal changed the project:\nbefore %q\nafter  %q", before, after)
			}
			if outside != "" {
				if got := exportTree(t, outside); len(got) > 0 {
					t.Fatalf("a refusal wrote through the symlink: %q", got)
				}
			}
		})
	}
}

// exportTree lists every path under dir, without following symlinks.
func exportTree(t *testing.T, dir string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != dir {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// A --write that stops part way is exit 3, lists the files it wrote, and
// says how to run again.
func TestExportPartialWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	project := exportProject(t, "schema: 1\nseats:\n  - handle: api\n    role: cto\n    runtime: claude\n", nil)
	skills := filepath.Join(project, ".agents", "skills")
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(skills, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(skills, 0o755) })
	out, _, err := captureOutput(t, func() error { return runExport([]string{"--project", project, "--write"}) })
	if ExitCode(err) != ExitPartial || !strings.HasSuffix(err.Error(), "; "+exportRerun) {
		t.Fatalf("got %v (exit %d), want exit 3 ending with the rerun sentence", err, ExitCode(err))
	}
	if want := "  done: .amq/launch.json\n  done: .amq/roles/cto.json\n"; !strings.HasSuffix(out, want) {
		t.Fatalf("output %q does not end with %q", out, want)
	}
}
