package initx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/provasign/shale/internal/store"
)

// Check is one doctor finding: OK or a problem with one actionable fix line.
type Check struct {
	Name string
	OK   bool
	Fix  string
}

// Doctor runs every setup check for the repo (plan C2).
func Doctor(repoRoot string) []Check {
	var checks []Check
	add := func(name string, ok bool, fix string) {
		checks = append(checks, Check{Name: name, OK: ok, Fix: fix})
	}

	add("steering prompt present", HasSteering(repoRoot),
		"run `shale init` — without the steering prompt no agent will declare intent")

	claudeOK := HasClaudeHooks(filepath.Join(repoRoot, ".claude", "settings.json"))
	if !claudeOK {
		if p, err := ClaudeSettingsPath(); err == nil {
			claudeOK = HasClaudeHooks(p)
		}
	}
	add("Claude Code capture hooks installed (repo or global)", claudeOK,
		"run `shale init` to write .claude/settings.json (or `shale init --global`)")

	add("multi-agent repo hook configs present", HasRepoHooks(repoRoot),
		"run `shale init` to write .github/hooks/shale.json, .cursor/hooks.json, .codex/hooks.json")

	_, err := os.Stat(filepath.Join(repoRoot, ".shale", "schema-version"))
	add(".shale/ scaffold present", err == nil, "run `shale init`")

	add("release archives leave out the evidence", EvidenceExcludedFromReleases(repoRoot),
		"run `shale init` — it adds .shale/.gitattributes (and .shale/go.mod in a Go module) so tag tarballs and Go module zips leave .shale/ out")

	wfPath := filepath.Join(repoRoot, ".github", "workflows", "shale.yml")
	wf, err := os.ReadFile(wfPath)
	add("workflow file present", err == nil, "run `shale init` to write .github/workflows/shale.yml")
	if err == nil {
		// ADR D12: a checkout step in this workflow is the one forbidden change.
		add("workflow does NOT check out PR code", !hasCheckoutStep(string(wf)),
			"REMOVE the checkout step from shale.yml — pull_request_target + checkout of PR code is a privilege-escalation hole")
	}

	add("pre-commit hook adds evidence to commits", HookRunsPrecommit(repoRoot),
		fmt.Sprintf("run `shale init` — it adds `shale precommit` to the hook at %s (honors core.hooksPath)", DisplayPreCommitHookPath(repoRoot)))

	add("pre-push hook does not commit during the push", !prePushCommits(repoRoot),
		prePushFix(repoRoot))

	// Events flowing: most recent capture activity, active or archived.
	add("capture events seen", lastActivity(repoRoot) != "",
		"no session events yet — run an agent session, or check hooks with the items above")

	return checks
}

// EvidenceExcludedFromReleases reports whether .shale/ is kept out of the
// archives a release is downloaded as: `git archive` (tag tarballs and zips)
// and, in a Go module, the module zip.
func EvidenceExcludedFromReleases(repoRoot string) bool {
	raw, err := os.ReadFile(filepath.Join(repoRoot, ArchiveAttributesPath))
	if err != nil || !strings.Contains(string(raw), "export-ignore") {
		return false
	}
	if IsGoModule(repoRoot) {
		if _, err := os.Stat(filepath.Join(repoRoot, EvidenceGoModPath)); err != nil {
			return false
		}
	}
	return true
}

// HookRunsFinalize reports whether the repo's effective pre-push hook exists
// and runs `shale finalize` — ours, or a user hook that added the line.
func HookRunsFinalize(repoRoot string) bool {
	raw, err := os.ReadFile(PrePushHookPath(repoRoot))
	return err == nil && strings.Contains(string(raw), "shale finalize")
}

// prePushCommits reports whether the pre-push hook runs `shale finalize
// --auto-commit`: an earlier release's hook, or a user hook that copied its
// line. A commit made there is left behind by the push it was meant for.
func prePushCommits(repoRoot string) bool {
	raw, err := os.ReadFile(PrePushHookPath(repoRoot))
	return err == nil && strings.Contains(string(raw), "shale finalize --auto-commit")
}

func prePushFix(repoRoot string) string {
	if IsOldPrePushHook(repoRoot) {
		return "run `shale init` — it replaces the hook an earlier Shale wrote, which left an evidence commit behind after each push"
	}
	return fmt.Sprintf("in %s, replace `shale finalize --auto-commit` with `shale prepush`; a commit made during a push is left behind by it", DisplayHookPath(repoRoot))
}

// HookRunsPrecommit reports whether the repo's pre-commit hook runs `shale
// precommit`, so commits carry the evidence of finished tasks.
func HookRunsPrecommit(repoRoot string) bool {
	raw, err := os.ReadFile(PreCommitHookPath(repoRoot))
	return err == nil && strings.Contains(string(raw), "shale precommit")
}

// DisplayPreCommitHookPath is DisplayHookPath for the pre-commit hook.
func DisplayPreCommitHookPath(repoRoot string) string {
	p := PreCommitHookPath(repoRoot)
	if rel, err := filepath.Rel(repoRoot, p); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return p
}

// DisplayHookPath returns the effective pre-push hook path, repo-relative
// when possible — for messages a user must act on.
func DisplayHookPath(repoRoot string) string {
	p := PrePushHookPath(repoRoot)
	if rel, err := filepath.Rel(repoRoot, p); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return p
}

// FinalizeHookWarning returns a one-line warning when recorded evidence can
// never publish: a git repo whose pre-push hook does not run `shale
// finalize` (the classic cause: init skipped an existing hook and the `!`
// line scrolled past). Empty when healthy, or when not a git repo.
func FinalizeHookWarning(repoRoot string) string {
	if _, err := os.Stat(filepath.Join(repoRoot, ".git")); err != nil {
		return ""
	}
	// Only opted-in repos (committed scaffold marker) get the lecture — in a
	// repo that never ran `shale init`, nothing was ever going to publish and
	// the warning is pure noise.
	if _, err := os.Stat(filepath.Join(repoRoot, ".shale", "schema-version")); err != nil {
		return ""
	}
	if HookRunsPrecommit(repoRoot) || HookRunsFinalize(repoRoot) {
		return ""
	}
	pending := 0
	if ids, err := store.ListSessions(repoRoot); err == nil {
		pending = len(ids)
	}
	return fmt.Sprintf("⚠ shale: %d recorded session(s) waiting, but the pre-commit hook at %s does not run `shale precommit` — evidence will not reach a commit; run `shale init`",
		pending, DisplayPreCommitHookPath(repoRoot))
}

// hasCheckoutStep detects an actual `uses: actions/checkout` workflow step,
// ignoring comments (the template's own "no actions/checkout" note must not
// trip the check).
func hasCheckoutStep(workflow string) bool {
	for _, line := range strings.Split(workflow, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-"))
		if strings.HasPrefix(trimmed, "uses:") && strings.Contains(trimmed, "actions/checkout") {
			return true
		}
	}
	return false
}

// lastActivity returns a human description of the latest capture, or "".
func lastActivity(repoRoot string) string {
	var latest time.Time
	consider := func(path string) {
		if fi, err := os.Stat(path); err == nil && fi.ModTime().After(latest) {
			latest = fi.ModTime()
		}
	}
	if ids, err := store.ListSessions(repoRoot); err == nil {
		for _, id := range ids {
			consider(store.SessionPath(repoRoot, id))
		}
	}
	if entries, err := os.ReadDir(filepath.Join(store.LocalDir(repoRoot), "archive")); err == nil {
		for _, e := range entries {
			consider(filepath.Join(store.LocalDir(repoRoot), "archive", e.Name()))
		}
	}
	if latest.IsZero() {
		return ""
	}
	return fmt.Sprintf("last capture %s", latest.Format(time.RFC3339))
}
