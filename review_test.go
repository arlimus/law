package main

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// newTestRepo creates a git repo with one commit and returns its path.
func newTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@t.co"},
		{"config", "user.name", "t"},
		{"commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func addBranchWorktree(t *testing.T, repoPath, branch string) string {
	t.Helper()
	path := filepath.Join(repoPath, branchPrefix+sanitizeBranch(branch))
	cmd := exec.Command("git", "-C", repoPath, "worktree", "add", "-q", "-b", branch, path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v\n%s", err, out)
	}
	return path
}

func TestBranchPRMarkerRoundTrip(t *testing.T) {
	repoPath := newTestRepo(t)
	wt := addBranchWorktree(t, repoPath, "dom/fix-this")

	if got := readBranchPR(wt); got != 0 {
		t.Fatalf("readBranchPR before write = %d, want 0", got)
	}
	if err := writeBranchPR(wt, 123); err != nil {
		t.Fatalf("writeBranchPR: %v", err)
	}
	if got := readBranchPR(wt); got != 123 {
		t.Fatalf("readBranchPR after write = %d, want 123", got)
	}
}

// The marker must not appear in the worktree's `git status` — it should live in
// the git admin dir, not the working tree.
func TestBranchPRMarkerInvisibleToGitStatus(t *testing.T) {
	repoPath := newTestRepo(t)
	wt := addBranchWorktree(t, repoPath, "feature")
	if err := writeBranchPR(wt, 7); err != nil {
		t.Fatalf("writeBranchPR: %v", err)
	}
	out, err := exec.Command("git", "-C", wt, "status", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("worktree status not clean after writing marker:\n%s", out)
	}
}

// listWorkspaces surfaces the recorded PR number on the branch workspace, which
// is what lets fetchPRs keep a merged PR in the list instead of collapsing it
// back to a bare branch row.
func TestListWorkspacesReadsBranchPR(t *testing.T) {
	repoPath := newTestRepo(t)
	wt := addBranchWorktree(t, repoPath, "dom/topic")
	repo := &Repo{Path: repoPath}

	ws := findBranch(listWorkspaces(repo), "dom/topic")
	if ws == nil {
		t.Fatal("branch workspace not listed")
	}
	if ws.PRNumber != 0 {
		t.Fatalf("PRNumber before marker = %d, want 0", ws.PRNumber)
	}

	if err := writeBranchPR(wt, 456); err != nil {
		t.Fatalf("writeBranchPR: %v", err)
	}
	ws = findBranch(listWorkspaces(repo), "dom/topic")
	if ws == nil {
		t.Fatal("branch workspace not listed after marker")
	}
	if ws.PRNumber != 456 {
		t.Fatalf("PRNumber after marker = %d, want 456", ws.PRNumber)
	}
}

func findBranch(all []workspace, branch string) *workspace {
	for i := range all {
		if all[i].Branch == branch {
			return &all[i]
		}
	}
	return nil
}

// When an open PR first matches a branch worktree by head ref, refreshBranches
// must persist the link and stop showing the worktree as a bare branch row.
func TestRefreshBranchesWritesMarkerForOpenPR(t *testing.T) {
	repoPath := newTestRepo(t)
	wt := addBranchWorktree(t, repoPath, "dom/feature")
	repo := &Repo{Path: repoPath}

	m := model{
		currentRepo: repo,
		prs: []pullRequest{
			{Number: 99, HeadRef: "dom/feature", Status: "open"},
		},
	}
	m.refreshBranches()

	if len(m.branches) != 0 {
		t.Fatalf("branch still shown as bare row: %+v", m.branches)
	}
	if m.prs[0].Path != wt {
		t.Fatalf("PR Path = %q, want worktree %q", m.prs[0].Path, wt)
	}
	if got := readBranchPR(wt); got != 99 {
		t.Fatalf("marker not persisted: readBranchPR = %d, want 99", got)
	}
}

// The regression: after the PR merges it drops out of the open list, but the
// branch worktree carries a marker so it stays a PR row (with merged status)
// instead of collapsing back to a bare branch. This mirrors what fetchPRs feeds
// refreshBranches once fetchClosedPR has recovered the merged PR.
func TestRefreshBranchesMergedPRDoesNotRevertToBranch(t *testing.T) {
	repoPath := newTestRepo(t)
	wt := addBranchWorktree(t, repoPath, "dom/feature")
	if err := writeBranchPR(wt, 99); err != nil {
		t.Fatalf("writeBranchPR: %v", err)
	}
	repo := &Repo{Path: repoPath}

	// PR 99 is now merged: no longer keyed by head ref (GitHub's open query
	// omits it), recovered by number with an empty HeadRef.
	m := model{
		currentRepo: repo,
		prs: []pullRequest{
			{Number: 99, Status: "merged"},
		},
	}
	m.refreshBranches()

	if len(m.branches) != 0 {
		t.Fatalf("merged PR reverted to bare branch row: %+v", m.branches)
	}
	if m.prs[0].Path != wt || !m.prs[0].InReview {
		t.Fatalf("merged PR row not linked to worktree: Path=%q InReview=%v", m.prs[0].Path, m.prs[0].InReview)
	}
}

func TestSanitizeBranchInput(t *testing.T) {
	cases := map[string]string{
		"feat/foo":            "feat/foo",
		" my branch\n":        "mybranch",
		"a\tb\r\nc":           "abc",
		"fix~1^:what?*[x]\\y": "fix1whatx]y",
		"dom/ünïcode-ok_1.2":  "dom/ünïcode-ok_1.2",
	}
	for in, want := range cases {
		if got := sanitizeBranchInput(in); got != want {
			t.Errorf("sanitizeBranchInput(%q) = %q, want %q", in, got, want)
		}
	}
}
