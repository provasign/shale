package initx

import (
	"archive/tar"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteSteeringIdempotent(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("# My project\n\nExisting instructions.\n"), 0o644)

	written, err := WriteSteering(root)
	if err != nil {
		t.Fatal(err)
	}
	// CLAUDE.md (existing, appended) + AGENTS.md (always-create).
	if len(written) != 2 {
		t.Fatalf("written = %v", written)
	}
	claude, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md"))
	if !strings.Contains(string(claude), "Existing instructions.") {
		t.Fatal("existing content lost")
	}
	if !strings.Contains(string(claude), "shale intent") || !strings.Contains(string(claude), "shale done") {
		t.Fatal("steering block incomplete")
	}
	if !HasSteering(root) {
		t.Fatal("HasSteering false after write")
	}

	// Second run: no-op.
	written2, err := WriteSteering(root)
	if err != nil || len(written2) != 0 {
		t.Fatalf("second run wrote %v (err %v)", written2, err)
	}
	claude2, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md"))
	if strings.Count(string(claude2), SteeringStart) != 1 {
		t.Fatal("steering block duplicated")
	}
}

func TestWriteSteeringDetectsAgents(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".github"), 0o755)
	os.MkdirAll(filepath.Join(root, ".cursor"), 0o755)

	written, err := WriteSteering(root)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(written, " ")
	if !strings.Contains(joined, "copilot-instructions.md") {
		t.Fatalf(".github present but no copilot steering: %v", written)
	}
	if !strings.Contains(joined, ".cursorrules") {
		t.Fatalf(".cursor present but no cursor steering: %v", written)
	}
	if strings.Contains(joined, "GEMINI.md") {
		t.Fatalf("GEMINI.md created without detection: %v", written)
	}
}

func TestInstallClaudeHooksMergesAndPreserves(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	existing := `{
  "model": "opus",
  "hooks": {
    "PostToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "other-tool record"}]}
    ]
  }
}`
	os.WriteFile(path, []byte(existing), 0o644)

	changed, err := InstallClaudeHooks(path)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	raw, _ := os.ReadFile(path)
	var settings map[string]any
	json.Unmarshal(raw, &settings)
	if settings["model"] != "opus" {
		t.Fatal("unrelated settings lost")
	}
	if !strings.Contains(string(raw), "other-tool record") {
		t.Fatal("pre-existing hook clobbered")
	}
	if !HasClaudeHooks(path) {
		t.Fatal("HasClaudeHooks false after install")
	}

	changed2, err := InstallClaudeHooks(path)
	if err != nil || changed2 {
		t.Fatalf("second install changed=%v err=%v", changed2, err)
	}
}

func TestInstallClaudeHooksRejectsBrokenJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	os.WriteFile(path, []byte("{broken"), 0o644)
	if _, err := InstallClaudeHooks(path); err == nil {
		t.Fatal("broken settings.json must error, not be silently replaced")
	}
}

func TestInstallRepoHooksAllAgentsGuardedIdempotent(t *testing.T) {
	root := t.TempDir()

	written, err := InstallRepoHooks(root)
	if err != nil {
		t.Fatal(err)
	}
	// All four files, no detection: the initializer can't know what agents
	// future contributors use (docs/product.md §4).
	if len(written) != 4 {
		t.Fatalf("written = %v", written)
	}
	for _, rel := range []string{
		filepath.Join(".claude", "settings.json"),
		filepath.Join(".github", "hooks", "shale.json"),
		filepath.Join(".cursor", "hooks.json"),
		filepath.Join(".codex", "hooks.json"),
	} {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("%s not written: %v", rel, err)
		}
		// Committed hooks must be self-guarding: silently inert when shale
		// is not on the contributor's PATH.
		if !strings.Contains(string(raw), "command -v shale >/dev/null 2>&1 &&") {
			t.Errorf("%s hook command is not guarded:\n%s", rel, raw)
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			t.Errorf("%s is not valid JSON", rel)
		}
	}
	assertRepoHookShapes(t, root)
	if !HasRepoHooks(root) {
		t.Fatal("HasRepoHooks false after install")
	}

	// Idempotent re-run.
	written2, err := InstallRepoHooks(root)
	if err != nil || len(written2) != 0 {
		t.Fatalf("re-run wrote %v (err %v)", written2, err)
	}
}

func assertRepoHookShapes(t *testing.T, root string) {
	t.Helper()

	read := func(rel string) map[string]any {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		return doc
	}

	// Copilot's repo format is flat handlers with explicit per-shell fields.
	copilot := read(filepath.Join(".github", "hooks", "shale.json"))
	postToolUse := hookEntries(t, copilot, "postToolUse")
	copilotHandler := postToolUse[0].(map[string]any)
	if _, ok := copilotHandler["command"]; ok {
		t.Fatalf("copilot repo hook must not use cross-platform command fallback: %#v", copilotHandler)
	}
	if bash, _ := copilotHandler["bash"].(string); !strings.Contains(bash, "command -v shale") || !strings.Contains(bash, "|| true") {
		t.Fatalf("copilot bash guard is not fail-open: %#v", copilotHandler)
	}
	if ps, _ := copilotHandler["powershell"].(string); !strings.Contains(ps, "Get-Command shale") {
		t.Fatalf("copilot powershell guard missing: %#v", copilotHandler)
	}

	// Codex's documented JSON shape is event -> matcher group -> hooks -> command handler.
	codex := read(filepath.Join(".codex", "hooks.json"))
	codexGroups := hookEntries(t, codex, "PostToolUse")
	codexGroup := codexGroups[0].(map[string]any)
	handlers, ok := codexGroup["hooks"].([]any)
	if !ok || len(handlers) != 1 {
		t.Fatalf("codex hook must use nested matcher-group shape: %#v", codexGroup)
	}
	codexHandler := handlers[0].(map[string]any)
	if command, _ := codexHandler["command"].(string); !strings.Contains(command, "command -v shale") || !strings.Contains(command, "|| true") {
		t.Fatalf("codex POSIX guard is not fail-open: %#v", codexHandler)
	}
	if win, _ := codexHandler["commandWindows"].(string); !strings.Contains(win, "where shale") || !strings.Contains(win, "|| ver >NUL") {
		t.Fatalf("codex Windows guard is not fail-open: %#v", codexHandler)
	}
}

func hookEntries(t *testing.T, doc map[string]any, event string) []any {
	t.Helper()
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("missing hooks object: %#v", doc)
	}
	entries, ok := hooks[event].([]any)
	if !ok || len(entries) == 0 {
		t.Fatalf("missing hook entries for %s: %#v", event, hooks)
	}
	return entries
}

func TestInstallRepoHooksPreservesForeignEntries(t *testing.T) {
	root := t.TempDir()
	cursorPath := filepath.Join(root, ".cursor", "hooks.json")
	os.MkdirAll(filepath.Dir(cursorPath), 0o755)
	existing := `{
  "version": 1,
  "hooks": {
    "postToolUse": [{"command": "other-tool audit"}]
  }
}`
	os.WriteFile(cursorPath, []byte(existing), 0o644)

	if _, err := InstallRepoHooks(root); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(cursorPath)
	if !strings.Contains(string(raw), "other-tool audit") {
		t.Fatal("foreign cursor hook clobbered")
	}
	if !strings.Contains(string(raw), "shale capture cursor") {
		t.Fatal("shale hook not merged alongside foreign entry")
	}
	if v, _ := func() (any, error) {
		var doc map[string]any
		err := json.Unmarshal(raw, &doc)
		return doc["version"], err
	}(); v != float64(1) {
		t.Fatal("version field lost in merge")
	}
}

func TestInstallRepoHooksRejectsBrokenJSON(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, ".codex", "hooks.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("{broken"), 0o644)
	if _, err := InstallRepoHooks(root); err == nil {
		t.Fatal("broken hooks.json must error, not be silently replaced")
	}
}

func TestInstallGlobalHooksDetectionGated(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)        // os.UserHomeDir on unix
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows

	// No agent dirs: nothing written.
	written, err := InstallGlobalHooks()
	if err != nil || len(written) != 0 {
		t.Fatalf("no agents: written=%v err=%v", written, err)
	}

	// Only Cursor present: only Cursor wired, with the PLAIN command (this
	// machine has shale — the user just ran it).
	os.MkdirAll(filepath.Join(home, ".cursor"), 0o755)
	written, err = InstallGlobalHooks()
	if err != nil || len(written) != 1 {
		t.Fatalf("cursor only: written=%v err=%v", written, err)
	}
	raw, _ := os.ReadFile(filepath.Join(home, ".cursor", "hooks.json"))
	if !strings.Contains(string(raw), `"shale capture cursor"`) {
		t.Fatalf("global cursor hook should use the plain command:\n%s", raw)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "hooks.json")); err == nil {
		t.Fatal("codex config written without ~/.codex present")
	}
}

// The evidence is committed, but a tag's source archive must not carry it,
// and in a Go module .shale/ must be a module of its own so the module zip
// leaves it out.
func TestScaffoldKeepsEvidenceOutOfReleases(t *testing.T) {
	root := gitRepo(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/app\n\ngo 1.22\n"), 0o644)
	os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	if EvidenceExcludedFromReleases(root) {
		t.Fatal("reported excluded before the scaffold was written")
	}
	if _, err := Scaffold(root, "redacted"); err != nil {
		t.Fatal(err)
	}
	if !EvidenceExcludedFromReleases(root) {
		t.Fatal("not reported excluded after the scaffold was written")
	}
	os.WriteFile(filepath.Join(root, ".shale", "0b5e5510.yaml"), []byte("intent: x\n"), 0o644)
	git("add", "-A")
	git("commit", "-q", "-m", "x")

	// Committed: the evidence travels with the code.
	if !strings.Contains(git("ls-files"), ".shale/0b5e5510.yaml") {
		t.Fatal("evidence is not committed")
	}
	// Archived (what GitHub serves for a tag): nothing under .shale/.
	tr := tar.NewReader(strings.NewReader(git("archive", "--format=tar", "HEAD")))
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		if strings.HasPrefix(h.Name, ".shale/") && h.Typeflag != tar.TypeDir {
			t.Errorf("git archive includes %s", h.Name)
		}
	}
	if !strings.Contains(strings.Join(names, " "), "main.go") {
		t.Errorf("git archive lost the code itself: %v", names)
	}

	// .shale/go.mod is a valid go.mod, so Go treats .shale/ as its own module.
	if _, err := exec.LookPath("go"); err == nil {
		cmd := exec.Command("go", "mod", "edit", "-json")
		cmd.Dir = filepath.Join(root, ".shale")
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
		raw, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(raw), `"Path": "shale-evidence"`) {
			t.Fatalf(".shale/go.mod does not parse as a module: %v\n%s", err, raw)
		}
	}
}

func TestScaffoldIdempotentAndPreserving(t *testing.T) {
	root := t.TempDir()
	written, err := Scaffold(root, "redacted")
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 6 { // no go.mod at the root: no .shale/go.mod
		t.Fatalf("written = %v", written)
	}
	if _, err := os.Stat(filepath.Join(root, EvidenceGoModPath)); !os.IsNotExist(err) {
		t.Fatal(".shale/go.mod written in a repository that is not a Go module")
	}
	wf, _ := os.ReadFile(filepath.Join(root, ".github", "workflows", "shale.yml"))
	if !strings.Contains(string(wf), "pull_request_target") {
		t.Fatal("workflow must use pull_request_target (ADR D12)")
	}
	if hasCheckoutStep(string(wf)) {
		t.Fatal("workflow must NEVER contain a checkout step (ADR D12)")
	}

	// User edits config; re-run must not clobber.
	cfgPath := filepath.Join(root, ".shale", "config.yaml")
	os.WriteFile(cfgPath, []byte("privacy: hash-only\n"), 0o644)
	written2, err := Scaffold(root, "redacted")
	if err != nil || len(written2) != 0 {
		t.Fatalf("re-scaffold wrote %v (err %v)", written2, err)
	}
	if LoadConfig(root).Privacy != "hash-only" {
		t.Fatal("user config clobbered")
	}
}

func TestLoadConfigDefaultsAndValidates(t *testing.T) {
	root := t.TempDir()
	if LoadConfig(root).Privacy != "redacted" {
		t.Fatal("default privacy must be redacted")
	}
	os.MkdirAll(filepath.Join(root, ".shale"), 0o755)
	os.WriteFile(filepath.Join(root, ".shale", "config.yaml"), []byte("privacy: shouty\n"), 0o644)
	if LoadConfig(root).Privacy != "redacted" {
		t.Fatal("invalid privacy must fall back to redacted")
	}
}

func TestInstallPrePushHook(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	skipped, err := InstallPrePushHook(root)
	if err != nil || skipped {
		t.Fatalf("skipped=%v err=%v", skipped, err)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".git", "hooks", "pre-push"))
	if err != nil || !strings.Contains(string(raw), "shale prepush") {
		t.Fatalf("hook content: %s (%v)", raw, err)
	}

	// Idempotent re-run.
	skipped, err = InstallPrePushHook(root)
	if err != nil || skipped {
		t.Fatalf("re-run skipped=%v err=%v", skipped, err)
	}

	// Foreign hook is never clobbered.
	foreign := "#!/bin/sh\necho mine\n"
	os.WriteFile(filepath.Join(root, ".git", "hooks", "pre-push"), []byte(foreign), 0o755)
	skipped, err = InstallPrePushHook(root)
	if err != nil || !skipped {
		t.Fatalf("foreign hook: skipped=%v err=%v", skipped, err)
	}
	raw, _ = os.ReadFile(filepath.Join(root, ".git", "hooks", "pre-push"))
	if string(raw) != foreign {
		t.Fatal("foreign hook clobbered")
	}
}

func TestInstallPrePushHookHonorsHooksPath(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "core.hooksPath", ".husky"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	skipped, err := InstallPrePushHook(root)
	if err != nil || skipped {
		t.Fatalf("skipped=%v err=%v", skipped, err)
	}
	// Writing to .git/hooks here would produce a hook git never runs.
	if _, err := os.Stat(filepath.Join(root, ".git", "hooks", "pre-push")); !os.IsNotExist(err) {
		t.Fatal("hook written to .git/hooks despite core.hooksPath override")
	}
	raw, err := os.ReadFile(filepath.Join(root, ".husky", "pre-push"))
	if err != nil || !strings.Contains(string(raw), "shale prepush") {
		t.Fatalf("hook at core.hooksPath: %s (%v)", raw, err)
	}

	// A manager-owned hook in the override dir is never clobbered.
	foreign := "#!/bin/sh\nnpx lint-staged\n"
	os.WriteFile(filepath.Join(root, ".husky", "pre-push"), []byte(foreign), 0o755)
	if skipped, err = InstallPrePushHook(root); err != nil || !skipped {
		t.Fatalf("foreign manager hook: skipped=%v err=%v", skipped, err)
	}

	// Doctor must diagnose the same location install used.
	hp := PrePushHookPath(root)
	if filepath.Base(filepath.Dir(hp)) != ".husky" {
		t.Fatalf("PrePushHookPath = %q, want under .husky", hp)
	}
}

func TestInstallPrePushHookInLinkedWorktree(t *testing.T) {
	main := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "t@e.com"},
		{"config", "user.name", "T"},
		{"config", "commit.gpgsign", "false"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = main
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	wt := filepath.Join(t.TempDir(), "wt")
	cmd := exec.Command("git", "worktree", "add", wt, "-b", "feature")
	cmd.Dir = main
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}

	// In a linked worktree .git is a file; hooks live in the main repo and
	// are shared. Install must land there, not error on .git/hooks.
	skipped, err := InstallPrePushHook(wt)
	if err != nil || skipped {
		t.Fatalf("worktree install: skipped=%v err=%v", skipped, err)
	}
	raw, err := os.ReadFile(filepath.Join(main, ".git", "hooks", "pre-push"))
	if err != nil || !strings.Contains(string(raw), "shale prepush") {
		t.Fatalf("hook not in main repo hooks dir: %s (%v)", raw, err)
	}
}

func TestDoctor(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir()) // isolate ClaudeSettingsPath

	// Fresh dir: everything fails but nothing panics, and every problem has
	// an actionable fix line.
	for _, c := range Doctor(root) {
		if !c.OK && c.Fix == "" {
			t.Errorf("check %q has no fix line", c.Name)
		}
	}

	// After init-equivalent setup most checks pass.
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = root
	cmd.Run()
	WriteSteering(root)
	InstallRepoHooks(root)
	Scaffold(root, "redacted")
	InstallPrePushHook(root)
	InstallPreCommitHook(root)

	results := map[string]bool{}
	for _, c := range Doctor(root) {
		results[c.Name] = c.OK
	}
	for _, name := range []string{
		"steering prompt present", ".shale/ scaffold present",
		"workflow file present", "workflow does NOT check out PR code",
		"pre-commit hook adds evidence to commits",
		"Claude Code capture hooks installed (repo or global)",
		"multi-agent repo hook configs present",
		"release archives leave out the evidence",
	} {
		if !results[name] {
			t.Errorf("check %q failed after full setup", name)
		}
	}

	// Inject the forbidden checkout step; doctor must scream.
	wf := filepath.Join(root, ".github", "workflows", "shale.yml")
	raw, _ := os.ReadFile(wf)
	os.WriteFile(wf, append(raw, []byte("      - uses: actions/checkout@v4\n")...), 0o644)
	for _, c := range Doctor(root) {
		if c.Name == "workflow does NOT check out PR code" && c.OK {
			t.Fatal("doctor missed the forbidden checkout step (ADR D12)")
		}
	}
}

// A repo that never opted in (no scaffold marker) must not get the dead-hook
// lecture — nothing there was ever going to publish.
func TestFinalizeHookWarningRequiresOptIn(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if w := FinalizeHookWarning(root); w != "" {
		t.Fatalf("warned in a non-opted-in repo: %q", w)
	}
	// Opt in: scaffold marker present, hook still dead → warn.
	if err := os.MkdirAll(filepath.Join(root, ".shale"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, ".shale", "schema-version"), []byte("0\n"), 0o644)
	if w := FinalizeHookWarning(root); w == "" {
		t.Fatal("opted-in repo with dead hook must warn")
	}
}

func TestClaudeAllowlistInstallAndRemove(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".claude", "settings.json")

	// Fresh install.
	changed, err := InstallClaudeAllowlist(path)
	if err != nil || !changed {
		t.Fatalf("install: changed=%v err=%v", changed, err)
	}
	// Idempotent.
	changed, err = InstallClaudeAllowlist(path)
	if err != nil || changed {
		t.Fatalf("re-install: changed=%v err=%v", changed, err)
	}

	// User adds their own entry alongside ours; removal must keep it.
	raw, _ := os.ReadFile(path)
	var settings map[string]any
	json.Unmarshal(raw, &settings)
	perms := settings["permissions"].(map[string]any)
	perms["allow"] = append(perms["allow"].([]any), "Bash(go test *)")
	out, _ := json.MarshalIndent(settings, "", "  ")
	os.WriteFile(path, out, 0o644)

	changed, err = RemoveClaudeAllowlist(path)
	if err != nil || !changed {
		t.Fatalf("remove: changed=%v err=%v", changed, err)
	}
	raw, _ = os.ReadFile(path)
	if strings.Contains(string(raw), "shale intent") || strings.Contains(string(raw), "shale done") {
		t.Fatalf("our entries survived removal: %s", raw)
	}
	if !strings.Contains(string(raw), "Bash(go test *)") {
		t.Fatalf("user entry lost: %s", raw)
	}
	// Nothing of ours left: removal is a no-op.
	changed, err = RemoveClaudeAllowlist(path)
	if err != nil || changed {
		t.Fatalf("re-remove: changed=%v err=%v", changed, err)
	}
}

// The pre-commit hook is often another tool's (Stele installs one ending in
// exec): Shale's line goes right after the shebang, so it runs first, and
// once only. Shale's own earlier pre-push script is replaced as ours.
func TestInstallPreCommitHookChainsAndPrePushUpgrades(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	hooks := filepath.Join(root, ".git", "hooks")
	stele := "#!/bin/sh\n# Stele (stele init)\ncommand -v stele >/dev/null 2>&1 || exit 0\nexec stele precommit\n"
	os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte(stele), 0o755)
	chained, err := InstallPreCommitHook(root)
	if err != nil || !chained {
		t.Fatalf("chained=%v err=%v", chained, err)
	}
	raw, _ := os.ReadFile(filepath.Join(hooks, "pre-commit"))
	lines := strings.Split(string(raw), "\n")
	if lines[0] != "#!/bin/sh" || !strings.Contains(lines[1], "shale precommit") || !strings.Contains(string(raw), "exec stele precommit") {
		t.Fatalf("pre-commit hook:\n%s", raw)
	}
	if chained, _ = InstallPreCommitHook(root); chained {
		t.Fatal("added twice")
	}
	if strings.Count(func() string { b, _ := os.ReadFile(filepath.Join(hooks, "pre-commit")); return string(b) }(), "shale precommit") != 1 {
		t.Fatal("line duplicated")
	}

	os.WriteFile(filepath.Join(hooks, "pre-push"), []byte(oldPrePushScripts[0]), 0o755)
	if skipped, err := InstallPrePushHook(root); err != nil || skipped {
		t.Fatalf("old script not upgraded: skipped=%v err=%v", skipped, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(hooks, "pre-push")); !strings.Contains(string(raw), "shale prepush") || strings.Contains(string(raw), "auto-commit") {
		t.Fatalf("pre-push hook:\n%s", raw)
	}
}

// A repo set up before v0.2.3 kept the pre-push hook that commits during
// the push until `shale init` ran again. UpgradeOldHooks replaces exactly
// that script, adds the pre-commit hook, and touches nothing else.
func TestUpgradeOldHooks(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	hooks := filepath.Join(root, ".git", "hooks")
	prePush := filepath.Join(hooks, "pre-push")
	doctorOK := func() bool {
		for _, c := range Doctor(root) {
			if c.Name == "pre-push hook does not commit during the push" {
				return c.OK
			}
		}
		t.Fatal("doctor has no pre-push check")
		return false
	}

	os.WriteFile(prePush, []byte(oldPrePushScripts[0]), 0o755)
	if doctorOK() {
		t.Fatal("doctor passed the committing hook")
	}
	if up, err := UpgradeOldHooks(root); err != nil || !up {
		t.Fatalf("upgraded=%v err=%v", up, err)
	}
	if raw, _ := os.ReadFile(prePush); string(raw) != prePushScript {
		t.Fatalf("pre-push hook:\n%s", raw)
	}
	if raw, _ := os.ReadFile(filepath.Join(hooks, "pre-commit")); string(raw) != preCommitScript {
		t.Fatalf("pre-commit hook:\n%s", raw)
	}
	if !doctorOK() {
		t.Fatal("doctor failed the current hook")
	}
	if up, _ := UpgradeOldHooks(root); up {
		t.Fatal("current hook reported as upgraded")
	}

	// A user's own hook that copied the line is reported, never rewritten.
	mine := "#!/bin/sh\nmake lint\nshale finalize --auto-commit\n"
	os.WriteFile(prePush, []byte(mine), 0o755)
	if up, _ := UpgradeOldHooks(root); up {
		t.Fatal("rewrote a user's hook")
	}
	if raw, _ := os.ReadFile(prePush); string(raw) != mine {
		t.Fatalf("user hook changed:\n%s", raw)
	}
	if doctorOK() {
		t.Fatal("doctor passed a user hook that commits during the push")
	}
}
