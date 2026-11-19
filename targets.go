package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Place is a skill as found in one folder of a target.
type Place struct {
	// Kind is "link", "copy", or "alias" for .claude's relative link to
	// the copy in .agents.
	Kind string `json:"kind"`
	// State is how the entry relates to the hub's skill of that name:
	//   linked    a symlink to the hub's skill, always current
	//   synced    a copy with the same contents
	//   outdated  a copy that differs
	//   conflict  the name is a hub skill's, but the entry links elsewhere
	//   foreign   the hub has no skill of that name
	State string `json:"state"`
	// LinkTo is where a symlink points.
	LinkTo string `json:"linkTo"`
}

// Installed describes one skill found in a target, in one or more folders.
type Installed struct {
	Name string `json:"name"`
	// State sums up the places: the worst of them.
	State string `json:"state"`
	// Places are the folders holding the skill.
	Places map[string]Place `json:"places"`
	// LinkTo is where a symlink of it points, for skills from elsewhere.
	LinkTo string `json:"linkTo"`
	// Trigger is "auto", "manual" or "mixed", read from the installed
	// files: whether agents may load the skill on their own (see trigger.go).
	Trigger string `json:"trigger"`
}

// TargetStatus is the result of scanning a target.
type TargetStatus struct {
	TargetID string      `json:"targetId"`
	Error    string      `json:"error"`
	Items    []Installed `json:"items"`
}

// shq quotes s for a POSIX shell.
func shq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// userPath is the PATH of the user's login shell. Apps started from the
// Finder get a minimal one, without npx and friends.
var userPath = sync.OnceValue(func() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	path := os.Getenv("PATH") + ":/opt/homebrew/bin:/usr/local/bin"
	out, err := exec.CommandContext(ctx, shell, "-ilc", `printf '__P__%s__P__' "$PATH"`).Output()
	if err == nil {
		if parts := strings.Split(string(out), "__P__"); len(parts) >= 3 && parts[1] != "" {
			path = parts[1]
		}
	}
	// exec.Command looks programs up in this process's PATH, not in the
	// command's environment.
	os.Setenv("PATH", path)
	return path
})

func commandEnv() []string {
	env := []string{"PATH=" + userPath(), "NO_COLOR=1", "FORCE_COLOR=0"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	return env
}

func sshArgs(host string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ControlMaster=auto",
		// Kept short: a socket path is limited to about 100 bytes.
		"-o", fmt.Sprintf("ControlPath=/tmp/skills-hub-%d-%%C", os.Getuid()),
		"-o", "ControlPersist=120",
		"--", host,
	}
}

// runScript runs a shell script on this machine, or on host over SSH, and
// returns its standard output.
func runScript(ctx context.Context, host, script string, stdin io.Reader) (string, error) {
	env := commandEnv() // before exec.Command: it settles PATH
	var cmd *exec.Cmd
	if host == "" {
		cmd = exec.CommandContext(ctx, "sh", "-c", script)
	} else {
		if strings.HasPrefix(host, "-") {
			return "", fmt.Errorf("无效的主机名 %q", host)
		}
		cmd = exec.CommandContext(ctx, "ssh", append(sshArgs(host), "sh -c "+shq(script))...)
	}
	cmd.Env = env
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", errors.New("操作超时")
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

// localBase is the directory of a target on this machine.
func localBase(t *Target) string {
	return expandHome(t.Path)
}

// shellBase is the target's directory as a shell word, for scripts that may
// run on another machine.
func shellBase(t *Target) string {
	if t.Host == "" {
		return shq(localBase(t))
	}
	p := strings.TrimSpace(t.Path)
	switch {
	case p == "~":
		return `"$HOME"`
	case strings.HasPrefix(p, "~/"):
		return `"$HOME"/` + shq(strings.TrimPrefix(p, "~/"))
	}
	return shq(p)
}

// shellWords quotes each item for a shell.
func shellWords(list []string) string {
	var out []string
	for _, s := range list {
		out = append(out, shq(s))
	}
	return strings.Join(out, " ")
}

// aliasLink is the relative link .claude/skills/<name> holds to the copy
// in .agents/skills/<name> of the same target.
func aliasLink(name string) string { return "../../.agents/skills/" + name }

// scanScript prints one line per entry of the skills directories of the
// folders given as arguments: folder, name, kind (link or dir), the link's
// destination or the directory's content hash, how Claude Code and Codex
// trigger the skill, and for an alias of .agents/skills the content hash of
// what it points to. The hash matches hashDir, the triggers readTrigger.
// Directories without a SKILL.md, such as Hermes's category folders, are not
// skills.
const scanScript = `
[ -d "$B" ] || { echo "目录不存在: $B" >&2; exit 1; }
H=sha256sum; command -v sha256sum >/dev/null 2>&1 || H="shasum -a 256"
for sub in "$@"; do
  d="$B/$sub/skills"
  [ -d "$d" ] || continue
  for e in "$d"/* "$d"/.[!.]*; do
    n=${e##*/}
    [ -L "$e" ] || [ -f "$e/SKILL.md" ] || continue
    c=auto; x=auto
    awk 'NR==1{if($0!~/^---[ \t\r]*$/)exit;next} /^---[ \t\r]*$/{exit} /^disable-model-invocation:[ \t]*.?[Tt][Rr][Uu][Ee]/{f=1;exit} END{exit !f}' "$e/SKILL.md" 2>/dev/null && c=manual
    grep -Eiq '^[ 	]+allow_implicit_invocation:[ 	]*.?false' "$e/agents/openai.yaml" 2>/dev/null && x=manual
    if [ -L "$e" ]; then
      l=$(readlink "$e"); h=-
      [ "$l" = "../../.agents/skills/$n" ] && [ -d "$e" ] && h=$(cd "$e" && find . -name .git -prune -o -type f ! -name .DS_Store -print0 | LC_ALL=C sort -z | xargs -0 $H | $H | cut -d' ' -f1)
      printf '%s\t%s\tlink\t%s\t%s\t%s\t%s\n' "$sub" "$n" "$l" "$c" "$x" "$h"
    elif [ -d "$e" ]; then
      h=$(cd "$e" && find . -name .git -prune -o -type f ! -name .DS_Store -print0 | LC_ALL=C sort -z | xargs -0 $H | $H | cut -d' ' -f1)
      printf '%s\t%s\tdir\t%s\t%s\t%s\t-\n' "$sub" "$n" "$h" "$c" "$x"
    fi
  done
done
`

type entry struct {
	kind    string // "link" or "dir"
	value   string // link destination or content hash
	trigger string // "auto", "manual" or "mixed"
	hash    string // for an alias, the content hash of its destination
}

func scanTarget(ctx context.Context, t *Target, skills []Skill) ([]Installed, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	items := []Installed{}
	if len(t.Folders) == 0 {
		return items, nil
	}
	script := "set -- " + shellWords(t.Folders) + "\nB=" + shellBase(t) + "\n" + scanScript
	out, err := runScript(ctx, t.Host, script, nil)
	if err != nil {
		return nil, err
	}
	found := map[string]map[string]entry{} // by name, then folder
	var order []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 7 || !slices.Contains(t.Folders, f[0]) {
			continue
		}
		folder, name := f[0], f[1]
		e := entry{f[2], f[3], combineTrigger(f[4], f[5]), f[6]}
		// A project's own skills folder, linked as a source, holds the
		// skills themselves rather than installs of them.
		if folder == "." && t.Host == "" && e.kind == "dir" && isSource(filepath.Join(localBase(t), "skills", name), skills) {
			continue
		}
		if found[name] == nil {
			found[name] = map[string]entry{}
			order = append(order, name)
		}
		found[name][folder] = e
	}

	byName := map[string]*Skill{}
	for i := range skills {
		if !skills[i].Conflict {
			byName[skills[i].Name] = &skills[i]
		}
	}
	for _, name := range order {
		skill := byName[name]
		it := Installed{Name: name, Places: map[string]Place{}}
		var states []string
		for _, folder := range t.Folders {
			e, ok := found[name][folder]
			if !ok {
				continue
			}
			if it.Trigger == "" {
				it.Trigger = e.trigger
			}
			p := Place{Kind: "copy"}
			switch {
			case e.kind == "dir":
				p.State = "outdated"
				if skill != nil && e.value == skill.Hash {
					p.State = "synced"
				}
			case e.value == aliasLink(name) && folder == ".claude":
				p.Kind = "alias"
				p.State = "outdated" // also when dangling
				if skill != nil && e.hash == skill.Hash {
					p.State = "synced"
				}
			default:
				p.Kind, p.LinkTo, p.State = "link", e.value, "conflict"
				if it.LinkTo == "" {
					it.LinkTo = e.value
				}
				if skill != nil && t.Host == "" && sameDir(filepath.Join(localBase(t), skillsDir(folder), name), skill.Path) {
					p.State = "linked"
				}
			}
			if skill == nil {
				p.State = "foreign"
			}
			states = append(states, p.State)
			it.Places[folder] = p
		}
		it.State = worst(states)
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

// worst sums up the states of a skill's places.
func worst(states []string) string {
	for _, s := range []string{"foreign", "conflict", "outdated", "synced"} {
		if contains(states, s) {
			return s
		}
	}
	return "linked"
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// sameDir reports whether two paths are the same directory once symlinks are
// resolved.
func sameDir(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// isSource reports whether dir is the directory a hub skill is read from.
func isSource(dir string, skills []Skill) bool {
	for _, s := range skills {
		if sameDir(dir, s.Path) {
			return true
		}
	}
	return false
}

// installOrder puts .agents first: a copy in .claude links to the one in
// .agents when both are chosen.
func installOrder(folders []string) []string {
	out := slices.Clone(folders)
	sort.SliceStable(out, func(i, j int) bool { return out[i] == ".agents" && out[j] != ".agents" })
	return out
}

// checkFolders makes sure the folders are the target's.
func checkFolders(t *Target, folders []string) error {
	if len(folders) == 0 {
		return errors.New("没有选择要安装到的文件夹")
	}
	for _, f := range folders {
		if !slices.Contains(t.Folders, f) {
			return fmt.Errorf("「%s」没有文件夹 %s", t.Name, f)
		}
	}
	return nil
}

// installSkills puts the skills into the skills directories of the chosen
// folders of the target, replacing entries of the same names.
func installSkills(ctx context.Context, t *Target, skills []Skill, folders []string) error {
	if err := checkFolders(t, folders); err != nil {
		return err
	}
	for _, s := range skills {
		if !validName(s.Name) {
			return fmt.Errorf("无效的技能名 %q", s.Name)
		}
	}
	folders = installOrder(folders)
	alias := t.Mode != "link" || t.Host != ""
	alias = alias && slices.Contains(folders, ".agents") && slices.Contains(folders, ".claude")
	if t.Host != "" {
		return installRemote(ctx, t, skills, folders, alias)
	}

	base := localBase(t)
	if st, err := os.Stat(base); err != nil || !st.IsDir() {
		return fmt.Errorf("目录不存在: %s", base)
	}
	// place puts one skill at dst by fn, unless dst already is the skill
	// itself (a linked folder that lives inside the target).
	place := func(s Skill, folder string, fn func(dst string) error) error {
		dir := filepath.Join(base, filepath.FromSlash(skillsDir(folder)))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		dst := filepath.Join(dir, s.Name)
		if sameDir(dst, s.Path) {
			if _, err := os.Readlink(dst); err != nil {
				return nil // the skill's own directory
			}
		}
		return fn(dst)
	}
	link := func(to string) func(string) error {
		return func(dst string) error {
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			return os.Symlink(to, dst)
		}
	}
	for _, s := range skills {
		for _, folder := range folders {
			var err error
			switch {
			case t.Mode == "link":
				err = place(s, folder, link(s.Path))
			case alias && folder == ".claude":
				err = place(s, folder, link(aliasLink(s.Name)))
			default:
				// Its own copy: Hermes refuses skill files that resolve
				// outside its skills directories.
				err = place(s, folder, func(dst string) error { return copySkill(s.Path, dst) })
			}
			if err != nil {
				return fmt.Errorf("%s: %w", s.Name, err)
			}
		}
	}
	return nil
}

func installRemote(ctx context.Context, t *Target, skills []Skill, folders []string, alias bool) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	var names []string
	for _, s := range skills {
		names = append(names, s.Name)
	}
	list := shellWords(names)
	script := "set -e\nB=" + shellBase(t) + "\n" +
		`[ -d "$B" ] || { echo "目录不存在: $B" >&2; exit 1; }` + "\n" +
		`T=$(mktemp -d); trap 'rm -rf "$T"' EXIT; (cd "$T" && tar -xf -)` + "\n"
	for _, f := range folders {
		script += `D="$B"/` + shq(skillsDir(f)) + `; mkdir -p "$D"` + "\n" +
			"for n in " + list + `; do rm -rf -- "$D/$n"; `
		if alias && f == ".claude" {
			script += `ln -s "../../.agents/skills/$n" "$D/$n"; done` + "\n"
		} else {
			script += `cp -R "$T/$n" "$D/$n"; done` + "\n"
		}
	}

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tarSkills(pw, skills)) }()
	_, err := runScript(ctx, t.Host, script, pr)
	pr.Close()
	return err
}

// uninstallSkills removes the named entries from the given folders of the
// target, or from all of them. Symlinks are removed, never followed. A
// directory that is the hub's own source of a skill is refused, except in a
// project's own skills folder, where it is the project's own skill and is
// left alone.
func uninstallSkills(ctx context.Context, t *Target, names []string, skills []Skill, folders []string) error {
	for _, n := range names {
		if !validName(n) {
			return fmt.Errorf("无效的技能名 %q", n)
		}
	}
	if len(folders) == 0 {
		folders = t.Folders
	}
	for _, f := range folders {
		if !slices.Contains(t.Folders, f) {
			return fmt.Errorf("「%s」没有文件夹 %s", t.Name, f)
		}
	}
	if t.Host == "" {
		base := localBase(t)
		for _, n := range names {
			for _, f := range folders {
				p := filepath.Join(base, filepath.FromSlash(skillsDir(f)), n)
				if st, err := os.Lstat(p); err == nil && st.IsDir() && isSource(p, skills) {
					if f == "." {
						continue
					}
					return fmt.Errorf("%s 是技能的源目录，不能在这里删除", p)
				}
				if err := os.RemoveAll(p); err != nil {
					return err
				}
			}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	script := "set -e\nB=" + shellBase(t) + "\n"
	for _, n := range names {
		for _, f := range folders {
			script += `rm -rf -- "$B"/` + shq(skillsDir(f)+"/"+n) + "\n"
		}
	}
	_, err := runScript(ctx, t.Host, script, nil)
	return err
}
