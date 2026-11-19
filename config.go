package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Target is a directory skills get installed to, on this machine or on an
// SSH host: a project, or the home directory of a machine ("全局"). Skills go
// into the target's folders, one per agent, each with a skills directory:
// <path>/<folder>/skills.
type Target struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Host is an SSH destination (e.g. an alias of ~/.ssh/config). Empty
	// means this machine.
	Host string `json:"host"`
	// Path is the directory. On a host it may start with ~; the home
	// directory is "~".
	Path string `json:"path"`
	// Global marks the home directory of the machine.
	Global bool `json:"global"`
	// Mode is "link" (symlink to the hub's copy) or "copy". Remote targets
	// always copy.
	Mode string `json:"mode"`
	// Folders are the agents' folders of the target, relative to Path, such
	// as ".agents", ".claude" or ".hermes/profiles/work". "." is Path itself,
	// for skills kept in <path>/skills.
	Folders []string `json:"folders"`
}

// LocalSource is a folder of the user's own skills that the hub reads in place.
type LocalSource struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// Config is everything the hub persists.
type Config struct {
	// StorePath is the project directory skills are installed into with
	// `npx skills add`; the hub distributes them from there.
	StorePath string        `json:"storePath"`
	Sources   []LocalSource `json:"sources"`
	Targets   []Target      `json:"targets"`
	// Groups overrides the group a skill is listed under, by skill name.
	Groups map[string]string `json:"groups"`
	// Triggers holds the user's manual/auto choice per skill name.
	Triggers map[string]TriggerOverride `json:"triggers"`
}

const localGlobalID = "local-global"

// defaultFolders are the folders a new project or home directory starts with.
var defaultFolders = []string{".agents", ".claude"}

func hubDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".skills-hub")
}

func configPath() string { return filepath.Join(hubDir(), "config.json") }

func loadConfig() (*Config, error) {
	cfg := &Config{}
	data, err := os.ReadFile(configPath())
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, err
		}
	}
	if cfg.StorePath == "" {
		cfg.StorePath = filepath.Join(hubDir(), "store")
	}
	if cfg.Groups == nil {
		cfg.Groups = map[string]string{}
	}
	if cfg.Triggers == nil {
		cfg.Triggers = map[string]TriggerOverride{}
	}
	if cfg.Sources == nil {
		cfg.Sources = []LocalSource{}
	}
	if cfg.Targets == nil {
		cfg.Targets = []Target{}
	}
	changed := migrateTargets(cfg)
	if cfg.global("") == nil {
		cfg.Targets = append([]Target{globalTarget(localGlobalID, "", "link")}, cfg.Targets...)
		changed = true
	}
	if changed && err == nil {
		if err := cfg.save(); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// globalTarget is the home directory of a machine.
func globalTarget(id, host, mode string) Target {
	return Target{ID: id, Name: "全局", Host: host, Path: "~", Global: true, Mode: mode, Folders: slices.Clone(defaultFolders)}
}

// homeChild returns the name of the folder p is in the home directory of
// its machine, such as ".claude" for ~/.claude, or "".
func homeChild(host, p string) string {
	p = strings.TrimRight(strings.TrimSpace(p), "/")
	if host == "" {
		home, _ := os.UserHomeDir()
		if rest, ok := strings.CutPrefix(p, home+"/"); ok {
			p = "~/" + rest
		}
	}
	rest, ok := strings.CutPrefix(p, "~/")
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return ""
	}
	return rest
}

// migrateTargets brings the targets of older versions, which have no
// folders, to the current form:
//   - a "global" target, which stood for ~/.agents/skills and
//     ~/.claude/skills, becomes the machine's home directory with the
//     folders .agents and .claude;
//   - a target that is a dot folder of the home directory, such as
//     ~/.agents, ~/.claude or ~/.hermes, becomes a folder of the home
//     directory, its skills staying in <folder>/skills;
//   - a project gets the folders .agents and .claude, and "." when skills
//     were installed into its own skills directory, as for Hermes.
func migrateTargets(cfg *Config) bool {
	changed := false
	var out []Target
	globalOf := func(host string) *Target {
		for i := range out {
			if out[i].Global && out[i].Host == host {
				return &out[i]
			}
		}
		return nil
	}
	for _, t := range cfg.Targets {
		if t.Folders != nil {
			out = append(out, t)
			continue
		}
		changed = true
		if t.Global {
			if g := globalOf(t.Host); g != nil {
				g.Folders = mergeFolders(g.Folders, defaultFolders...)
				continue
			}
			out = append(out, globalTarget(t.ID, t.Host, t.Mode))
			continue
		}
		if name := homeChild(t.Host, t.Path); strings.HasPrefix(name, ".") {
			if g := globalOf(t.Host); g != nil {
				g.Folders = mergeFolders(g.Folders, name)
				continue
			}
			g := globalTarget(t.ID, t.Host, t.Mode)
			g.Folders = []string{name}
			out = append(out, g)
			continue
		}
		t.Folders = slices.Clone(defaultFolders)
		if ownSkills(cfg, &t) {
			t.Folders = append(t.Folders, ".")
		}
		out = append(out, t)
	}
	if changed {
		// The home directory's folders in the usual order.
		for i := range out {
			if out[i].Global {
				out[i].Folders = mergeFolders(intersect(defaultFolders, out[i].Folders), out[i].Folders...)
			}
		}
		cfg.Targets = out
	}
	return changed
}

// ownSkills reports whether skills were installed into a project's own
// skills directory, the way older versions did for Hermes.
func ownSkills(cfg *Config, t *Target) bool {
	if strings.Contains(t.Path, ".hermes") {
		return true
	}
	if t.Host != "" {
		return false
	}
	dir := filepath.Join(expandHome(t.Path), "skills")
	for _, s := range cfg.Sources {
		if sameDir(dir, s.Path) {
			return false
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "SKILL.md")); err == nil {
			return true
		}
	}
	return false
}

func mergeFolders(list []string, add ...string) []string {
	out := slices.Clone(list)
	for _, f := range add {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func intersect(a, b []string) []string {
	var out []string
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// cleanFolder checks a folder of a target and puts it in canonical form.
func cleanFolder(f string) (string, error) {
	f = strings.TrimSpace(f)
	if f == "" {
		return "", errors.New("请填写文件夹")
	}
	if strings.ContainsAny(f, "\t\n\r\\") || strings.HasPrefix(f, "/") || strings.HasPrefix(f, "~") {
		return "", errors.New("文件夹要写成相对于项目的路径，如 .pi")
	}
	f = path.Clean(f)
	if f == ".." || strings.HasPrefix(f, "../") {
		return "", errors.New("文件夹不能在项目之外")
	}
	return f, nil
}

// skillsDir is the skills directory of a folder, relative to the target.
func skillsDir(folder string) string { return path.Join(folder, "skills") }

// samePath compares two target paths, ignoring a trailing slash.
func samePath(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func (c *Config) save() error {
	if err := os.MkdirAll(hubDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}

func (c *Config) target(id string) *Target {
	for i := range c.Targets {
		if c.Targets[i].ID == id {
			return &c.Targets[i]
		}
	}
	return nil
}

// global is the home directory target of a machine.
func (c *Config) global(host string) *Target {
	for i := range c.Targets {
		if c.Targets[i].Global && c.Targets[i].Host == host {
			return &c.Targets[i]
		}
	}
	return nil
}

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// expandHome turns a leading ~ into the home directory of this machine.
func expandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}
