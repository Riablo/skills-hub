package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain keeps the tests away from the user's config: saving one writes
// to ~/.skills-hub.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "skills-hub-home")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture builds a store with two skills and a linked folder with one.
func fixture(t *testing.T) (*Config, []Skill) {
	t.Helper()
	root := t.TempDir()
	store := filepath.Join(root, "store")
	write(t, filepath.Join(store, ".agents/skills", "alpha", "SKILL.md"), "---\nname: alpha\ndescription: >\n  First\n  skill.\n---\nbody")
	write(t, filepath.Join(store, ".agents/skills", "alpha", "scripts", "run it.sh"), "echo hi")
	write(t, filepath.Join(store, ".agents/skills", "alpha", ".DS_Store"), "junk")
	write(t, filepath.Join(store, ".agents/skills", "beta", "SKILL.md"), "---\nname: beta\ndescription: \"Second: skill\"\n---\n")
	write(t, filepath.Join(store, "skills-lock.json"), `{"version":1,"skills":{"alpha":{"source":"acme/skills"}}}`)
	mine := filepath.Join(root, "mine")
	write(t, filepath.Join(mine, "gamma", "SKILL.md"), "---\nname: gamma\ndescription: Local\n---\n")

	cfg := &Config{StorePath: store, Sources: []LocalSource{{ID: "s", Path: mine}}, Groups: map[string]string{"beta": "custom"}}
	return cfg, scanSkills(cfg)
}

func find(items []Installed, name string) *Installed {
	for i := range items {
		if items[i].Name == name {
			return &items[i]
		}
	}
	return nil
}

func TestScanSkills(t *testing.T) {
	_, skills := fixture(t)
	if len(skills) != 3 {
		t.Fatalf("got %d skills", len(skills))
	}
	got := map[string]Skill{}
	for _, s := range skills {
		got[s.Name] = s
	}
	if s := got["alpha"]; s.Description != "First skill." || s.Group != "acme/skills" || s.Origin != "store" {
		t.Errorf("alpha: %+v", s)
	}
	if s := got["beta"]; s.Description != "Second: skill" || s.Group != "custom" {
		t.Errorf("beta: %+v", s)
	}
	if s := got["gamma"]; s.Origin != "local" || s.Group != "mine" {
		t.Errorf("gamma: %+v", s)
	}
}

func TestTriggerOverride(t *testing.T) {
	cfg, _ := fixture(t)
	cfg.Triggers = map[string]TriggerOverride{}
	alpha := filepath.Join(cfg.StorePath, ".agents/skills", "alpha")
	beta := filepath.Join(cfg.StorePath, ".agents/skills", "beta")
	get := func(name string) Skill {
		for _, s := range scanSkills(cfg) {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("no skill %s", name)
		return Skill{}
	}
	if s := get("alpha"); s.Trigger != "auto" || s.Override != "" {
		t.Fatalf("alpha at first: %+v", s)
	}

	// Auto by its author, manual by the user: both agents' files say so.
	cfg.Triggers["alpha"] = TriggerOverride{Mode: "manual"}
	if _, err := applyOverrides(cfg); err != nil {
		t.Fatal(err)
	}
	if s := get("alpha"); s.Claude != "manual" || s.Codex != "manual" || s.Override != "manual" || s.AuthorTrigger != "auto" {
		t.Errorf("alpha overridden: %+v", s)
	}
	if name, desc := frontmatter(filepath.Join(alpha, "SKILL.md")); name != "alpha" || desc != "First skill." {
		t.Errorf("frontmatter damaged: %q %q", name, desc)
	}

	// An update from the source replaces the files; the choice comes back,
	// and the new contents stay.
	write(t, filepath.Join(alpha, "SKILL.md"), "---\nname: alpha\ndescription: v2\n---\nnew body")
	os.RemoveAll(filepath.Join(alpha, "agents"))
	if changed, err := applyOverrides(cfg); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if s := get("alpha"); s.Trigger != "manual" || s.Description != "v2" {
		t.Errorf("alpha after update: %+v", s)
	}
	if changed, _ := applyOverrides(cfg); changed {
		t.Error("applyOverrides is not idempotent")
	}

	// Manual by its author, with other settings in openai.yaml: auto by
	// the user keeps the rest of both files.
	write(t, filepath.Join(beta, "SKILL.md"), "---\nname: beta\ndisable-model-invocation: true\ndescription: B\n---\nbody")
	write(t, filepath.Join(beta, "agents", "openai.yaml"), "interface:\n  display_name: \"Beta\"\npolicy:\n  allow_implicit_invocation: false\n")
	if s := get("beta"); s.Trigger != "manual" {
		t.Fatalf("beta by author: %+v", s)
	}
	cfg.Triggers["beta"] = TriggerOverride{Mode: "auto"}
	applyOverrides(cfg)
	s := get("beta")
	if s.Trigger != "auto" || s.AuthorTrigger != "manual" || s.Description != "B" {
		t.Errorf("beta overridden: %+v", s)
	}
	yaml, _ := os.ReadFile(filepath.Join(beta, "agents", "openai.yaml"))
	if string(yaml) != "interface:\n  display_name: \"Beta\"\npolicy:\n  allow_implicit_invocation: true\n" {
		t.Errorf("openai.yaml: %q", yaml)
	}

	// A policy block without the key, and no trailing newline.
	write(t, filepath.Join(beta, "agents", "openai.yaml"), "policy:\ninterface:\n  display_name: x")
	setCodexTrigger(beta, "manual")
	yaml, _ = os.ReadFile(filepath.Join(beta, "agents", "openai.yaml"))
	if string(yaml) != "policy:\n  allow_implicit_invocation: false\ninterface:\n  display_name: x" {
		t.Errorf("openai.yaml with empty policy: %q", yaml)
	}
}

func mustScan(t *testing.T, target *Target, skills []Skill) []Installed {
	t.Helper()
	items, err := scanTarget(context.Background(), target, skills)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

var both = []string{".agents", ".claude"}

// at returns the kind and state of a skill in a folder, or "".
func at(it *Installed, folder string) string {
	if it == nil {
		return "<missing>"
	}
	p, ok := it.Places[folder]
	if !ok {
		return ""
	}
	return p.Kind + "/" + p.State
}

func TestInstallCopyAndLink(t *testing.T) {
	ctx := context.Background()
	cfg, skills := fixture(t)
	proj := t.TempDir()

	// Copy mode: .agents holds the copy, .claude a relative link to it.
	target := &Target{ID: "p", Path: proj, Mode: "copy", Folders: both}
	if err := installSkills(ctx, target, skills, both); err != nil {
		t.Fatal(err)
	}
	items := mustScan(t, target, skills)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		it := find(items, name)
		if it == nil || it.State != "synced" || at(it, ".agents") != "copy/synced" || at(it, ".claude") != "alias/synced" {
			t.Errorf("%s after copy: %+v", name, it)
		}
	}
	if _, err := os.Stat(filepath.Join(proj, ".claude/skills", "alpha", "scripts", "run it.sh")); err != nil {
		t.Errorf("claude alias does not resolve: %v", err)
	}
	if _, err := os.Stat(filepath.Join(proj, ".agents/skills", "alpha", ".DS_Store")); err == nil {
		t.Error(".DS_Store was copied")
	}

	// The scan reads the installed copies' triggers like readTrigger does.
	for _, it := range items {
		if it.Trigger != "auto" {
			t.Errorf("%s trigger: %q", it.Name, it.Trigger)
		}
	}
	setClaudeTrigger(filepath.Join(proj, ".agents/skills", "beta"), "manual")
	setCodexTrigger(filepath.Join(proj, ".agents/skills", "gamma"), "manual")
	setClaudeTrigger(filepath.Join(proj, ".agents/skills", "gamma"), "manual")
	items = mustScan(t, target, skills)
	if got := find(items, "beta").Trigger; got != "mixed" {
		t.Errorf("beta trigger: %q", got)
	}
	if got := find(items, "gamma").Trigger; got != "manual" {
		t.Errorf("gamma trigger: %q", got)
	}
	if err := installSkills(ctx, target, skills, both); err != nil {
		t.Fatal(err)
	}

	// The hub's skill changes: the copy and its alias are outdated until
	// reinstalled.
	write(t, filepath.Join(cfg.StorePath, ".agents/skills", "alpha", "SKILL.md"), "---\nname: alpha\n---\nv2")
	skills = scanSkills(cfg)
	items = mustScan(t, target, skills)
	if it := find(items, "alpha"); it.State != "outdated" || at(it, ".claude") != "alias/outdated" {
		t.Errorf("alpha after change: %+v", it)
	}
	if it := find(items, "beta"); it.State != "synced" {
		t.Errorf("beta after change: %+v", it)
	}

	// Something the hub does not know is foreign.
	write(t, filepath.Join(proj, ".agents/skills", "other", "SKILL.md"), "x")
	if it := find(mustScan(t, target, skills), "other"); it == nil || it.State != "foreign" {
		t.Errorf("other: %+v", it)
	}

	// Link mode replaces the copies with symlinks to the hub's skills.
	target.Mode = "link"
	if err := installSkills(ctx, target, skills[:1], both); err != nil {
		t.Fatal(err)
	}
	first := skills[0].Name
	if it := find(mustScan(t, target, skills), first); it.State != "linked" || at(it, ".agents") != "link/linked" || at(it, ".claude") != "link/linked" {
		t.Errorf("%s after link: %+v", first, it)
	}
	if err := uninstallSkills(ctx, target, []string{first, "other"}, skills, nil); err != nil {
		t.Fatal(err)
	}
	items = mustScan(t, target, skills)
	if find(items, first) != nil || find(items, "other") != nil {
		t.Errorf("still installed: %+v", items)
	}
	if _, err := os.Stat(skills[0].Path); err != nil {
		t.Errorf("uninstalling a link removed the hub's skill: %v", err)
	}
}

// A linked folder that is the target's own skills directory must survive
// both installing into and uninstalling from that target.
func TestSourceInsideTarget(t *testing.T) {
	ctx := context.Background()
	proj := t.TempDir()
	write(t, filepath.Join(proj, ".agents/skills", "own", "SKILL.md"), "---\nname: own\n---\n")
	cfg := &Config{StorePath: filepath.Join(proj, "nostore"), Sources: []LocalSource{{ID: "s", Path: filepath.Join(proj, ".agents/skills")}}, Groups: map[string]string{}}
	skills := scanSkills(cfg)
	if len(skills) != 1 {
		t.Fatalf("got %d skills", len(skills))
	}
	target := &Target{ID: "p", Path: proj, Mode: "link", Folders: both}
	if err := installSkills(ctx, target, skills, both); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(proj, ".agents/skills", "own", "SKILL.md")); err != nil {
		t.Fatalf("source destroyed by install: %v", err)
	}
	if it := find(mustScan(t, target, skills), "own"); it == nil || it.State != "linked" && it.State != "synced" {
		t.Errorf("own: %+v", it)
	}
	if err := uninstallSkills(ctx, target, []string{"own"}, skills, nil); err == nil {
		t.Error("uninstall removed a source directory")
	}
	if _, err := os.Stat(filepath.Join(proj, ".agents/skills", "own", "SKILL.md")); err != nil {
		t.Fatalf("source destroyed by uninstall: %v", err)
	}
}

// Skills go into the chosen folders only; a refresh keeps each skill
// where it is, and an uninstall can be limited to some folders.
func TestFolders(t *testing.T) {
	ctx := context.Background()
	cfg, _ := fixture(t)
	proj := t.TempDir()
	// Hermes keeps category folders beside its skills.
	write(t, filepath.Join(proj, "skills", "productivity", "DESCRIPTION.md"), "category")
	write(t, filepath.Join(proj, "skills", "productivity", "pdf", "SKILL.md"), "---\nname: pdf\n---\n")
	cfg.Targets = []Target{{ID: "p", Path: proj, Mode: "copy", Folders: []string{".agents", ".claude", "."}}}
	h := &Hub{cfg: cfg}

	if err := h.AddFolder("p", " .pi/ "); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{".pi", "../x", "/abs", "~/x", ""} {
		if err := h.AddFolder("p", bad); err == nil {
			t.Errorf("added folder %q", bad)
		}
	}
	if got := cfg.Targets[0].Folders; strings.Join(got, ",") != ".agents,.claude,.,.pi" {
		t.Fatalf("folders: %q", got)
	}
	if err := h.Install(ctx, "p", []string{"alpha"}, []string{".pi"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Install(ctx, "p", []string{"beta"}, []string{".agents", ".claude", ".", ".pi"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Install(ctx, "p", []string{"beta"}, []string{".nope"}); err == nil {
		t.Error("installed into a folder the target does not have")
	}
	check := func() {
		t.Helper()
		items := h.ScanTarget(ctx, "p").Items
		if len(items) != 2 {
			t.Errorf("items: %+v", items)
		}
		if it := find(items, "alpha"); it == nil || it.State != "synced" || len(it.Places) != 1 || at(it, ".pi") != "copy/synced" {
			t.Errorf("alpha: %+v", it)
		}
		if it := find(items, "beta"); it == nil || it.State != "synced" || at(it, ".claude") != "alias/synced" || at(it, ".") != "copy/synced" || at(it, ".pi") != "copy/synced" {
			t.Errorf("beta: %+v", it)
		}
	}
	check()
	write(t, filepath.Join(cfg.StorePath, ".agents/skills", "alpha", "SKILL.md"), "---\nname: alpha\n---\nv2")
	if err := h.Install(ctx, "p", []string{"alpha", "beta"}, nil); err != nil {
		t.Fatal(err)
	}
	check()
	if err := h.Install(ctx, "p", []string{"gamma"}, nil); err == nil {
		t.Error("refreshed a skill that is not installed")
	}

	if err := h.Uninstall(ctx, "p", []string{"beta"}, []string{".pi"}); err != nil {
		t.Fatal(err)
	}
	if it := find(h.ScanTarget(ctx, "p").Items, "beta"); it == nil || len(it.Places) != 3 || at(it, ".pi") != "" {
		t.Errorf("beta after uninstalling from .pi: %+v", it)
	}
	if err := h.Uninstall(ctx, "p", []string{"alpha", "beta"}, nil); err != nil {
		t.Fatal(err)
	}
	if items := h.ScanTarget(ctx, "p").Items; len(items) != 0 {
		t.Errorf("left after uninstall: %+v", items)
	}
	if _, err := os.Stat(filepath.Join(proj, "skills", "productivity", "pdf", "SKILL.md")); err != nil {
		t.Errorf("category folder removed: %v", err)
	}

	// A removed folder is no longer scanned; its files stay.
	h.Install(ctx, "p", []string{"gamma"}, []string{".pi"})
	if err := h.RemoveFolder("p", ".pi"); err != nil {
		t.Fatal(err)
	}
	if items := h.ScanTarget(ctx, "p").Items; len(items) != 0 {
		t.Errorf("removed folder scanned: %+v", items)
	}
	if _, err := os.Stat(filepath.Join(proj, ".pi/skills/gamma/SKILL.md")); err != nil {
		t.Errorf("removing a folder deleted skills: %v", err)
	}
}

// A project's skills folder linked as a source holds the project's own
// skills, not installs: it is neither listed nor removed.
func TestOwnSkillsSource(t *testing.T) {
	ctx := context.Background()
	proj := t.TempDir()
	write(t, filepath.Join(proj, "skills", "own", "SKILL.md"), "---\nname: own\n---\n")
	cfg := &Config{StorePath: filepath.Join(proj, "nostore"), Sources: []LocalSource{{ID: "s", Path: filepath.Join(proj, "skills")}}, Groups: map[string]string{}}
	skills := scanSkills(cfg)
	target := &Target{ID: "p", Path: proj, Mode: "copy", Folders: []string{".agents", "."}}
	if items := mustScan(t, target, skills); len(items) != 0 {
		t.Errorf("source listed as installed: %+v", items)
	}
	if err := installSkills(ctx, target, skills, []string{".agents", "."}); err != nil {
		t.Fatal(err)
	}
	if it := find(mustScan(t, target, skills), "own"); it == nil || len(it.Places) != 1 || at(it, ".agents") != "copy/synced" {
		t.Errorf("own: %+v", it)
	}
	if err := uninstallSkills(ctx, target, []string{"own"}, skills, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(proj, "skills", "own", "SKILL.md")); err != nil {
		t.Fatalf("source destroyed by uninstall: %v", err)
	}
}

// The home directory is a target like a project, at ~.
func TestGlobal(t *testing.T) {
	ctx := context.Background()
	cfg, skills := fixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	g := globalTarget("g", "", "copy")
	if err := installSkills(ctx, &g, skills, both); err != nil {
		t.Fatal(err)
	}
	if it := find(mustScan(t, &g, skills), "alpha"); at(it, ".agents") != "copy/synced" || at(it, ".claude") != "alias/synced" {
		t.Errorf("alpha: %+v", it)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude/skills/alpha")); err != nil {
		t.Error(err)
	}
	g.Mode = "link"
	if err := installSkills(ctx, &g, skills, []string{".claude"}); err != nil {
		t.Fatal(err)
	}
	if it := find(mustScan(t, &g, skills), "beta"); at(it, ".claude") != "link/linked" || at(it, ".agents") != "copy/synced" {
		t.Errorf("beta: %+v", it)
	}
	_ = cfg

	h := &Hub{cfg: &Config{Targets: []Target{g}}}
	if err := h.RemoveTarget("g"); err == nil {
		t.Error("removed this machine's home directory")
	}
	if _, err := h.AddProject(ctx, "", "~", ""); err == nil {
		t.Error("added the home directory as a project")
	}
}

// The targets of older versions get folders.
func TestMigrate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	proj := filepath.Join(home, "p")
	hermesProfile := filepath.Join(home, "hp")
	write(t, filepath.Join(hermesProfile, "skills", "x", "SKILL.md"), "x")
	src := filepath.Join(home, "src")
	write(t, filepath.Join(src, "skills", "y", "SKILL.md"), "y")
	list := func(cfg *Config) []string {
		var got []string
		for _, tg := range cfg.Targets {
			got = append(got, strings.Join([]string{tg.ID, tg.Host, tg.Path, tg.Mode, strings.Join(tg.Folders, ",")}, " "))
		}
		return got
	}
	check := func(config string, want []string) {
		t.Helper()
		write(t, configPath(), config)
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		got := list(cfg)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("targets:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		again, _ := loadConfig()
		if strings.Join(list(again), "\n") != strings.Join(got, "\n") {
			t.Error("migration not saved")
		}
	}

	// The first versions: a global target per machine.
	check(`{"sources":[{"id":"s","path":"`+filepath.Join(src, "skills")+`"}],"targets":[
		{"id":"local-global","name":"全局","host":"","path":"","global":true,"mode":"link"},
		{"id":"p","name":"proj","host":"","path":"`+proj+`","global":false,"mode":"copy"},
		{"id":"hp","name":"hp","host":"","path":"`+hermesProfile+`","global":false,"mode":"copy"},
		{"id":"src","name":"src","host":"","path":"`+src+`","global":false,"mode":"copy"},
		{"id":"r","name":"全局","host":"box","path":"","global":true,"mode":"copy"},
		{"id":"rh","name":".hermes","host":"box","path":"~/.hermes/","global":false,"mode":"copy"},
		{"id":"rp","name":"rp","host":"box","path":"~/work/rp","global":false,"mode":"copy"}]}`, []string{
		"local-global  ~ link .agents,.claude",
		"p  " + proj + " copy .agents,.claude",
		"hp  " + hermesProfile + " copy .agents,.claude,.",
		"src  " + src + " copy .agents,.claude",
		"r box ~ copy .agents,.claude,.hermes",
		"rp box ~/work/rp copy .agents,.claude",
	})

	// The version with ~/.agents and ~/.claude as targets of their own.
	check(`{"targets":[
		{"id":"local-global","name":".agents","host":"","path":"`+filepath.Join(home, ".agents")+`","mode":"link"},
		{"id":"c","name":".claude","host":"","path":"`+filepath.Join(home, ".claude")+`","mode":"link"},
		{"id":"p","name":"proj","host":"","path":"`+proj+`","mode":"copy"},
		{"id":"ra","name":".agents","host":"box","path":"~/.agents","mode":"copy"},
		{"id":"rd","name":".dsh","host":"box","path":"~/.dsh","mode":"copy"},
		{"id":"rc","name":".claude","host":"box","path":"~/.claude","mode":"copy"}]}`, []string{
		"local-global  ~ link .agents,.claude",
		"p  " + proj + " copy .agents,.claude",
		"ra box ~ copy .agents,.claude,.dsh",
	})

	// A first start lists this machine's home directory.
	os.Remove(configPath())
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := list(cfg); len(got) != 1 || got[0] != "local-global  ~ link .agents,.claude" {
		t.Errorf("first start: %q", got)
	}
}

// Remote installs need a reachable host: SKILLS_HUB_TEST_HOST=name go test
func TestRemote(t *testing.T) {
	host := os.Getenv("SKILLS_HUB_TEST_HOST")
	if host == "" {
		t.Skip("SKILLS_HUB_TEST_HOST not set")
	}
	ctx := context.Background()
	_, skills := fixture(t)
	dir := "/tmp/skills-hub-test-" + newID()
	if _, err := runScript(ctx, host, "mkdir "+shq(dir), nil); err != nil {
		t.Fatal(err)
	}
	defer runScript(ctx, host, "rm -rf "+shq(dir), nil)

	folders := []string{".agents", ".claude", ".", ".pi agent"}
	target := &Target{ID: "r", Host: host, Path: dir, Mode: "copy", Folders: folders}
	if err := installSkills(ctx, target, skills, folders); err != nil {
		t.Fatal(err)
	}
	items := mustScan(t, target, skills)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		it := find(items, name)
		if it == nil || it.State != "synced" || at(it, ".claude") != "alias/synced" || at(it, ".") != "copy/synced" || at(it, ".pi agent") != "copy/synced" {
			t.Errorf("%s: %+v", name, it)
		}
	}
	if err := uninstallSkills(ctx, target, []string{"alpha"}, skills, []string{".pi agent"}); err != nil {
		t.Fatal(err)
	}
	if it := find(mustScan(t, target, skills), "alpha"); it == nil || len(it.Places) != 3 {
		t.Errorf("after uninstalling from one folder: %+v", it)
	}
	if err := uninstallSkills(ctx, target, []string{"alpha"}, skills, nil); err != nil {
		t.Fatal(err)
	}
	items = mustScan(t, target, skills)
	if find(items, "alpha") != nil || find(items, "beta") == nil {
		t.Errorf("after uninstall: %+v", items)
	}
}
