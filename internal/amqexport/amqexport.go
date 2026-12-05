// Package amqexport maps a squad.yaml to the files the Agent Message Queue
// launcher reads natively, so the same seats start with plain `amq setup` and
// `amq launch`: <project>/.amq/launch.json, one role file per role and
// command under <project>/.amq/roles/, and one skill per squad role that
// carries the role's prose. It is pure: it maps what it is handed (the parsed
// squad, the keys squad.yaml sets and each role's text) and touches no file;
// the export verb reads the inputs, checks the targets and writes.
//
// The formats are AMQ's, written as plain JSON (AMQ's module is not imported
// for them): AMQ decodes both files strictly, so only the fields below are
// emitted.
package amqexport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/omriariav/amq-squad/v3/internal/team"
)

// Refusal codes of export. Every refusal is decided before anything is
// written.
const (
	CodeSquadMissing  = "export_squad_missing"      // no squad.yaml at the project
	CodeSquadInvalid  = "export_squad_invalid"      // squad.yaml does not load
	CodeRoleMissing   = "export_role_missing"       // a seat's role is neither a catalog role nor staged
	CodeEffortInvalid = "export_effort_invalid"     // a seat's effort is one AMQ's adapter refuses
	CodeNameCollision = "export_name_collision"     // two sources give one generated name
	CodeNameInvalid   = "export_name_invalid"       // a generated name fails AMQ's handle rule or the skill name rule
	CodeTargetExists  = "export_target_exists"      // a file export would write exists; it never overwrites
	CodePathBlocked   = "export_path_blocked"       // a directory on the way to a target is a symlink or not a directory
	CodeCredential    = "export_refused_credential" // the output or a file would carry a credential-shaped value
)

// Refusal is an export refusal. Items name every source or path behind it.
type Refusal struct {
	Code   string
	Detail string
	Items  []string
}

func (r *Refusal) Error() string {
	s := r.Code + ": " + r.Detail
	if len(r.Items) > 0 {
		s += " [" + strings.Join(r.Items, "; ") + "]"
	}
	return s
}

// The AMQ paths, project-relative.
const (
	LaunchFile = ".amq/launch.json"
	RolesDir   = ".amq/roles"
	SkillsDir  = ".agents/skills"
)

// skillLinkDirs are the project skill directories of the harnesses that do
// not read .agents/skills (Codex and Pi do); each holds a relative symlink to
// the skill for a role one of its seats holds.
var skillLinkDirs = map[string]string{"claude": ".claude/skills", "grok": ".grok/skills"}

// RoleText is the prose of one squad role, as a seat gets it today.
type RoleText struct {
	Label string // the role's label, for the skill's description
	Text  string // the role text; a staged role's frontmatter is removed here
}

// Input is everything the mapping reads.
type Input struct {
	Squad team.Squad
	Keys  []string            // the top-level keys squad.yaml sets, in file order
	Roles map[string]RoleText // by squad role id, for every role a seat holds
}

// File is one file or symlink export would write.
type File struct {
	Rel     string      // project-relative slash path
	Mode    os.FileMode // 0644 for a file; 0 for a symlink
	Content []byte      // nil for a symlink
	Link    string      // the symlink's relative target; "" for a file
}

// SeatMap is one seat's line in the report.
type SeatMap struct {
	Handle, Runtime, RoleFile string
}

// Plan is the result of Build. Producing it changes nothing on disk.
type Plan struct {
	Session string
	Seats   []SeatMap
	Files   []File
	Dropped []string // one line per squad.yaml key or seat setting AMQ has no place for
	Notes   []string // the other report lines (a dropped model, a cursor seat's first message)
}

// Targets are the paths export must find absent: every file and symlink, and
// each skill directory.
func (p *Plan) Targets() []string {
	var out []string
	seen := map[string]bool{}
	add := func(rel string) {
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	for _, f := range p.Files {
		if strings.HasPrefix(f.Rel, SkillsDir+"/") {
			add(strings.TrimSuffix(f.Rel, "/SKILL.md"))
			continue
		}
		add(f.Rel)
	}
	return out
}

var (
	// AMQ's handle rule, which a role name follows.
	amqHandle = regexp.MustCompile(`^[a-z0-9_][a-z0-9_-]*$`)
	// The Agent Skills name rule: lowercase letters, digits and single
	// hyphens, at most 64 characters, matching its directory.
	skillName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
)

// SkillName is the skill that carries a squad role's prose.
func SkillName(roleID string) string { return "squad-" + roleID }

// InitialInput is the one line a role file hands its seat.
func InitialInput(roleID string) string {
	return "Use the " + SkillName(roleID) + " skill for this seat."
}

// Build maps the squad. It refuses a role without text, an effort AMQ's
// adapter refuses, a generated name that two sources share, and a generated
// name AMQ or a skill loader would refuse.
func Build(in Input) (*Plan, error) {
	seats := in.Squad.Resolved()
	p := &Plan{Session: in.Squad.Session}

	// group each role's seats by the command its role file would carry
	var roleOrder []string
	groups := map[string][]string{} // role -> distinct command keys
	for _, s := range seats {
		if !slices.Contains(roleOrder, s.Role) {
			roleOrder = append(roleOrder, s.Role)
		}
		key := commandKey(s)
		if !slices.Contains(groups[s.Role], key) {
			groups[s.Role] = append(groups[s.Role], key)
		}
	}
	var missing []string
	for _, id := range roleOrder {
		if _, ok := in.Roles[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, &Refusal{Code: CodeRoleMissing, Detail: "a seat's role is neither a catalog role nor staged at .amq-squad/roles/<id>.md", Items: missing}
	}
	var badEffort []string
	for _, s := range seats {
		if accepted, checked := adapterEfforts[s.Runtime]; checked && s.Effort != "" && !slices.Contains(accepted, s.Effort) {
			badEffort = append(badEffort, fmt.Sprintf("seat %s (%s) effort %q, accepted: %s", s.Handle, s.Runtime, s.Effort, strings.Join(accepted, ", ")))
		}
	}
	if len(badEffort) > 0 {
		return nil, &Refusal{Code: CodeEffortInvalid, Detail: "AMQ's adapter refuses a seat's effort; set one it accepts in squad.yaml", Items: badEffort}
	}

	// name every role file, then refuse a collision or a bad name before
	// any content is made
	names := make([]string, len(seats))
	source := map[string]string{}
	var collisions, invalid []string
	for i, s := range seats {
		name, src := s.Role, "role "+s.Role
		if len(groups[s.Role]) > 1 {
			name, src = s.Role+"-"+s.Handle, "role "+s.Role+" for seat "+s.Handle
		}
		names[i] = name
		if prev, ok := source[name]; ok {
			if c := fmt.Sprintf("%s/%s.json from %s and from %s", RolesDir, name, prev, src); prev != src && !slices.Contains(collisions, c) {
				collisions = append(collisions, c)
			}
			continue
		}
		source[name] = src
		if !amqHandle.MatchString(name) {
			invalid = append(invalid, fmt.Sprintf("role file %q from %s fails AMQ's handle rule (lowercase a-z, 0-9, _ and -, not starting with -)", name, src))
		}
	}
	for _, id := range roleOrder {
		if n := SkillName(id); len(n) > 64 || !skillName.MatchString(n) {
			invalid = append(invalid, fmt.Sprintf("skill %q from role %s fails the skill name rule (lowercase a-z, 0-9 and single hyphens, at most 64 characters)", n, id))
		}
	}
	if len(collisions) > 0 {
		return nil, &Refusal{Code: CodeNameCollision, Detail: "two sources give one role file name; rename a role in squad.yaml", Items: collisions}
	}
	if len(invalid) > 0 {
		return nil, &Refusal{Code: CodeNameInvalid, Detail: "a generated name would be refused", Items: invalid}
	}

	// .amq/launch.json: one seat per squad.yaml seat, in order
	launch := launchFile{Schema: 1, DefaultSession: in.Squad.Session, Layout: layout{Type: "columns"}}
	for i, s := range seats {
		launch.Agents = append(launch.Agents, launchSeat{Handle: s.Handle, Role: names[i]})
		p.Seats = append(p.Seats, SeatMap{Handle: s.Handle, Runtime: s.Runtime, RoleFile: names[i]})
	}
	if err := p.addJSON(LaunchFile, launch); err != nil {
		return nil, err
	}

	// the role files, in the order of the first seat that holds each
	written := map[string]bool{}
	for i, s := range seats {
		cmd, adapter, dropped := command(s)
		for _, d := range dropped {
			p.Notes = append(p.Notes, fmt.Sprintf("seat %s (%s): %s", s.Handle, s.Runtime, d))
		}
		if written[names[i]] {
			continue
		}
		written[names[i]] = true
		rf := roleFile{Schema: 1, Adapter: adapter, Command: cmd, ResumePolicy: "resume"}
		if s.Runtime == "cursor-agent" {
			p.Notes = append(p.Notes, fmt.Sprintf("seat %s (cursor-agent): AMQ's cursor adapter takes no initial input, so %s/%s.json has none; send the seat %q in its first AMQ message", s.Handle, RolesDir, names[i], InitialInput(s.Role)))
		} else {
			v := InitialInput(s.Role)
			sum := sha256.Sum256([]byte(v))
			rf.InitialInput = &initialInput{Kind: "argument", Value: v, SHA256: "sha256:" + hex.EncodeToString(sum[:])}
		}
		if err := p.addJSON(RolesDir+"/"+names[i]+".json", rf); err != nil {
			return nil, err
		}
	}

	// one skill per role, and the links for the harnesses that need them
	for _, id := range roleOrder {
		name := SkillName(id)
		p.Files = append(p.Files, File{Rel: SkillsDir + "/" + name + "/SKILL.md", Mode: 0o644, Content: skillDoc(name, in.Roles[id])})
	}
	for _, rt := range []string{"claude", "grok"} {
		for _, id := range roleOrder {
			if slices.ContainsFunc(seats, func(s team.Seat) bool { return s.Role == id && s.Runtime == rt }) {
				name := SkillName(id)
				p.Files = append(p.Files, File{Rel: skillLinkDirs[rt] + "/" + name, Link: "../../" + SkillsDir + "/" + name})
			}
		}
	}

	if slices.ContainsFunc(seats, func(s team.Seat) bool { return s.Runtime == "claude" || s.Runtime == "codex" }) {
		p.Notes = append(p.Notes, "amq-squad's own permission and sandbox flags (--permission-mode, --sandbox, --ask-for-approval, -c sandbox_workspace_write.*) are not carried: a role's command holds only the model and the effort")
	}
	if in.Squad.Session == "" {
		p.Notes = append(p.Notes, "squad.yaml names no session, so launch.json names no default_session and AMQ uses its own default")
	}
	p.Dropped = dropped(in)
	return p, nil
}

// adapterEfforts are the effort values AMQ's launch adapters accept, by
// runtime, matched exactly: claude and grok as --effort, codex as
// -c model_reasoning_effort=. A role file carrying any other value is refused
// by amq setup and amq launch. cursor-agent and pi carry no effort, so theirs
// is dropped and not checked.
var adapterEfforts = map[string][]string{
	"claude": {"low", "medium", "high", "xhigh", "max"},
	"grok":   {"low", "medium", "high", "xhigh", "max"},
	"codex":  {"minimal", "low", "medium", "high", "xhigh"},
}

// command is the role file's command for a seat: what AMQ's adapter admits
// of seatlaunch.ProviderArgs, without amq-squad's sandbox and permission
// flags. It returns the explicit adapter ("" when AMQ's default, the
// executable, is the adapter) and a line for each value it drops.
func command(s team.Seat) (cmd []string, adapter string, dropped []string) {
	flagged := func(flag, v string) []string {
		if v == "" {
			return nil
		}
		return []string{flag, v}
	}
	cmd = []string{s.Runtime}
	switch s.Runtime {
	case "claude", "grok":
		cmd = append(cmd, flagged("--model", s.Model)...)
		cmd = append(cmd, flagged("--effort", s.Effort)...)
	case "codex":
		cmd = append(cmd, flagged("--model", s.Model)...)
		if s.Effort != "" {
			cmd = append(cmd, "-c", "model_reasoning_effort="+s.Effort)
		}
	case "cursor-agent":
		adapter = "cursor"
		cmd = append(cmd, flagged("--model", s.Model)...)
		if s.Effort != "" {
			dropped = append(dropped, fmt.Sprintf("effort %s dropped (AMQ's cursor adapter maps --model only)", s.Effort))
		}
	case "pi":
		if s.Model != "" {
			dropped = append(dropped, fmt.Sprintf("model %s dropped (AMQ's pi adapter admits no argument)", s.Model))
		}
		if s.Effort != "" {
			dropped = append(dropped, fmt.Sprintf("effort %s dropped (AMQ's pi adapter admits no argument)", s.Effort))
		}
	}
	return cmd, adapter, dropped
}

// commandKey groups a role's seats: seats whose role files would be equal
// share one.
func commandKey(s team.Seat) string {
	cmd, adapter, _ := command(s)
	return adapter + "\x00" + strings.Join(cmd, "\x00")
}

// skillDoc is a role's SKILL.md: frontmatter naming the skill, then the text.
func skillDoc(name string, r RoleText) []byte {
	label := strings.Join(strings.Fields(r.Label), " ")
	desc := label + " - the seat role converted from amq-squad"
	var b bytes.Buffer
	fmt.Fprintf(&b, "---\nname: %s\ndescription: %s\n---\n\n", name, quote(desc))
	text := strings.TrimLeft(r.Text, "\n")
	b.WriteString(strings.TrimRight(text, "\n") + "\n")
	return b.Bytes()
}

// quote is a YAML double-quoted scalar (a JSON string is one).
func quote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

// StripFrontmatter removes a leading `---` block (closed by `---` or `...`),
// as the role package reads a staged role; text without one is unchanged.
func StripFrontmatter(text string) string {
	s := strings.TrimPrefix(text, "\ufeff")
	first, rest, ok := strings.Cut(s, "\n")
	if !ok || strings.TrimSpace(first) != "---" {
		return text
	}
	lines := strings.Split(rest, "\n")
	for i, ln := range lines {
		if t := strings.TrimSpace(ln); t == "---" || t == "..." {
			return strings.Join(lines[i+1:], "\n")
		}
	}
	return text
}

// dropReasons are the squad.yaml keys AMQ has no place for, with the reason.
// Every other grant key (narrow or add) is dropped as a grant narrowing.
var dropReasons = map[string]string{
	"lead":                 "AMQ gives a role no meaning and has no lead",
	"lead_mode":            "AMQ gives a role no meaning and has no lead",
	"execution_mode":       "amq-squad's execution mode; AMQ launches the seats as declared",
	"control_root":         "amq-squad's control root; AMQ launches from the project",
	"target_project_root":  "amq-squad's target project; AMQ launches from the project",
	"shared_cwd_exception": "amq-squad's shared-directory exception; AMQ has none",
	"operator_interaction": "amq-squad's gate answering; AMQ has no gates",
	"task_budget":          "amq-squad's task store; AMQ has no tasks",
}

// dropped lists, once each, the keys squad.yaml sets that AMQ has no place
// for: top-level keys in file order, then the seat settings.
func dropped(in Input) []string {
	grant := map[string]bool{}
	for _, k := range team.SquadKeys {
		if k.Relation == team.RelNarrow || k.Relation == team.RelAdd {
			grant[k.Name] = true
		}
	}
	var out []string
	for _, k := range in.Keys {
		switch {
		case dropReasons[k] != "":
			out = append(out, k+": "+dropReasons[k])
		case grant[k]:
			out = append(out, k+": an amq-squad grant narrowing; AMQ has no grant")
		}
	}
	if in.Squad.Defaults.Tools != "" {
		out = append(out, "defaults.tools: amq-squad's tool policy; AMQ has none")
	}
	seatKey := func(name, reason string, set func(team.Seat) bool) {
		var hs []string
		for _, s := range in.Squad.Seats {
			if set(s) {
				hs = append(hs, s.Handle)
			}
		}
		if len(hs) > 0 {
			out = append(out, fmt.Sprintf("seats[].%s (%s): %s", name, strings.Join(hs, ", "), reason))
		}
	}
	seatKey("worktree", "AMQ launches every seat in the project", func(s team.Seat) bool { return s.Worktree != "" })
	seatKey("tools", "amq-squad's tool policy; AMQ has none", func(s team.Seat) bool { return s.Tools != "" })
	seatKey("actor_mode", "amq-squad's commit step; AMQ has none", func(s team.Seat) bool { return s.ActorMode != "" })
	return out
}

// addJSON adds a JSON file: two-space indent, a final newline, mode 0644.
func (p *Plan) addJSON(rel string, v any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	p.Files = append(p.Files, File{Rel: rel, Mode: 0o644, Content: b.Bytes()})
	return nil
}

// Report is the text export prints. With contents it ends with every file
// and its content (the dry run).
func (p *Plan) Report(project string, wrote, contents bool) string {
	var b strings.Builder
	if wrote {
		b.WriteString("amq-squad export: wrote the files below.\n")
	} else {
		b.WriteString("amq-squad export: dry run. Nothing was written; pass --write to write the files below.\n")
	}
	fmt.Fprintf(&b, "\nproject: %s\n", project)
	b.WriteString("\nseats (squad.yaml -> .amq/launch.json):\n")
	for _, s := range p.Seats {
		fmt.Fprintf(&b, "  %s (%s): role %s\n", s.Handle, s.Runtime, s.RoleFile)
	}
	verb := "would write"
	if wrote {
		verb = "wrote"
	}
	fmt.Fprintf(&b, "\n%s:\n", verb)
	for _, f := range p.Files {
		if f.Link != "" {
			fmt.Fprintf(&b, "  %s -> %s (symlink)\n", f.Rel, f.Link)
			continue
		}
		fmt.Fprintf(&b, "  %s (%04o)\n", f.Rel, uint32(f.Mode))
	}
	fmt.Fprintf(&b, "\nnot converted, %d:\n", len(p.Dropped)+len(p.Notes))
	if len(p.Dropped)+len(p.Notes) == 0 {
		b.WriteString("  none\n")
	}
	for _, d := range p.Dropped {
		fmt.Fprintf(&b, "  %s\n", d)
	}
	for _, n := range p.Notes {
		fmt.Fprintf(&b, "  %s\n", n)
	}
	b.WriteString("\nnext steps:\n")
	b.WriteString("  1. in the project, run: amq setup (it previews and checks .amq/launch.json; it needs an AMQ release that supports launch roles)\n")
	b.WriteString("  2. then: amq launch\n")
	b.WriteString("  team rules (.amq-squad/team-rules.md) and briefs (.amq-squad/briefs/) are not converted: AMQ reads rules from the repository's instruction file (AGENTS.md or CLAUDE.md)\n")
	if contents {
		for _, f := range p.Files {
			if f.Link != "" {
				continue
			}
			fmt.Fprintf(&b, "\n--- %s\n%s", f.Rel, f.Content)
		}
	}
	return b.String()
}

type launchFile struct {
	Schema         int          `json:"schema"`
	DefaultSession string       `json:"default_session,omitempty"`
	Agents         []launchSeat `json:"agents"`
	Layout         layout       `json:"layout"`
}

type launchSeat struct {
	Handle string `json:"handle"`
	Role   string `json:"role"`
}

type layout struct {
	Type string `json:"type"`
}

type roleFile struct {
	Schema       int           `json:"schema"`
	Adapter      string        `json:"adapter,omitempty"`
	Command      []string      `json:"command"`
	ResumePolicy string        `json:"resume_policy"`
	InitialInput *initialInput `json:"initial_input,omitempty"`
}

type initialInput struct {
	Kind   string `json:"kind"`
	Value  string `json:"value"`
	SHA256 string `json:"sha256"`
}
