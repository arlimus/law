package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type pullRequest struct {
	Number    int
	Title     string
	Author    string
	HeadRef   string
	CreatedAt time.Time
	InReview  bool
	// Status is a lifecycle state: "open", "draft", "merged", "closed",
	// "unknown", or "do-not-merge". The last is not native to GitHub — it's
	// derived from a label matching doNotMergeRe and takes precedence over
	// "open"/"draft" to signal the author doesn't want it merged yet.
	Status string
	// Path is the worktree backing this PR locally, when one exists. Set live
	// by refreshBranches; not parsed from the gh API. May be a .review<N>
	// directory (from `gh pr checkout`) or a .branch-<x> directory (when the
	// PR was opened from a branch workspace via "push and open PR").
	Path string
}

// workspace is a worktree directory under a repo root, either backing a PR
// review (.review<N>) or a pre-PR local branch (.branch-*).
type workspace struct {
	Path     string
	Branch   string // empty for PR workspaces
	PRNumber int    // .review<N> number, or a branch workspace's recorded PR (see readBranchPR); 0 if neither
}

// wsKey identifies a workspace within the model. Exactly one field is set.
type wsKey struct {
	PRNumber int
	Branch   string
}

func prKey(n int) wsKey        { return wsKey{PRNumber: n} }
func branchKey(b string) wsKey { return wsKey{Branch: b} }
func (k wsKey) isZero() bool   { return k.PRNumber == 0 && k.Branch == "" }
func (k wsKey) isBranch() bool { return k.Branch != "" }
func (k wsKey) isPR() bool     { return k.PRNumber > 0 }

// humanizeAgo renders a past duration as a short relative string like "3d" or "2mo".
func humanizeAgo(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := max(time.Since(t), 0)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dw", int(d/(7*24*time.Hour)))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%dmo", int(d/(30*24*time.Hour)))
	default:
		return fmt.Sprintf("%dy", int(d/(365*24*time.Hour)))
	}
}

const (
	reviewPrefix = ".review"
	branchPrefix = ".branch-"
)

func parseReviewDir(name string) (int, bool) {
	if !strings.HasPrefix(name, reviewPrefix) {
		return 0, false
	}
	n, err := strconv.Atoi(name[len(reviewPrefix):])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func inProgressReviews(repoPath string) []int {
	entries, err := os.ReadDir(repoPath)
	if err != nil {
		return nil
	}
	var nums []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if n, ok := parseReviewDir(e.Name()); ok {
			nums = append(nums, n)
		}
	}
	sort.Ints(nums)
	return nums
}

// sanitizeBranch converts a branch name into a flat directory-safe form by
// replacing "/" with "--". The reverse mapping is recovered live from git, so
// this only needs to be deterministic — not invertible.
func sanitizeBranch(name string) string {
	return strings.ReplaceAll(name, "/", "--")
}

func branchWorkspacePath(repo *Repo, branchName string) string {
	return filepath.Join(repo.Path, branchPrefix+sanitizeBranch(branchName))
}

// listWorkspaces enumerates all worktree directories directly under repo.Path
// (both PR reviews and pre-PR branches). For branch workspaces the actual
// branch name is read back from git so it survives any folder-name sanitization.
func listWorkspaces(repo *Repo) []workspace {
	entries, err := os.ReadDir(repo.Path)
	if err != nil {
		return nil
	}
	var out []workspace
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		path := filepath.Join(repo.Path, name)
		if n, ok := parseReviewDir(name); ok {
			out = append(out, workspace{Path: path, PRNumber: n})
			continue
		}
		if strings.HasPrefix(name, branchPrefix) {
			branch := readWorktreeBranch(path)
			if branch == "" {
				continue
			}
			out = append(out, workspace{Path: path, Branch: branch, PRNumber: readBranchPR(path)})
		}
	}
	return out
}

func readWorktreeBranch(path string) string {
	cmd := exec.Command("git", "-C", path, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// doNotMergeRe matches labels signalling the author doesn't want the PR
// merged, e.g. "do not merge", "do-not-merge", "DO NOT MERGE".
var doNotMergeRe = regexp.MustCompile(`(?i)do.not.merge`)

// labelName mirrors the shape of a GitHub label in the pulls API.
type labelName struct {
	Name string `json:"name"`
}

func hasDoNotMergeLabel(labels []labelName) bool {
	for _, l := range labels {
		if doNotMergeRe.MatchString(l.Name) {
			return true
		}
	}
	return false
}

// branchPRMarker names the file that records which PR a branch workspace was
// pushed into. It lives in the worktree's per-worktree git admin directory
// (.git/worktrees/<id>/) rather than the worktree tree itself, so it never
// shows up in `git status` and is removed automatically when the worktree is.
const branchPRMarker = "law-pr"

func branchPRMarkerPath(worktreePath string) (string, bool) {
	cmd := exec.Command("git", "-C", worktreePath, "rev-parse", "--absolute-git-dir")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		return "", false
	}
	return filepath.Join(dir, branchPRMarker), true
}

// readBranchPR returns the PR number a branch workspace was pushed into, or 0
// if the workspace has no such marker (or it can't be read).
func readBranchPR(worktreePath string) int {
	path, ok := branchPRMarkerPath(worktreePath)
	if !ok {
		return 0
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// writeBranchPR records that the branch workspace at worktreePath now backs the
// given PR, so once that PR is merged/closed it is still recovered by fetchPRs
// instead of collapsing back to a bare branch row.
func writeBranchPR(worktreePath string, prNumber int) error {
	if prNumber <= 0 {
		return nil
	}
	path, ok := branchPRMarkerPath(worktreePath)
	if !ok {
		return fmt.Errorf("resolve git dir for %s", worktreePath)
	}
	return os.WriteFile(path, []byte(strconv.Itoa(prNumber)+"\n"), 0o644)
}

func fetchPRs(repo *Repo) ([]pullRequest, error) {
	owner, name, ok := repo.ownerRepo()
	if !ok {
		return nil, fmt.Errorf("not a github repo URL: %s", repo.URL)
	}

	endpoint := fmt.Sprintf("repos/%s/%s/pulls?state=open&per_page=100", owner, name)
	cmd := exec.Command("gh", "api", "--paginate", endpoint)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("gh api failed: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("running gh: %w", err)
	}

	var raw []struct {
		Number    int       `json:"number"`
		Title     string    `json:"title"`
		CreatedAt time.Time `json:"created_at"`
		Draft     bool      `json:"draft"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Labels []labelName `json:"labels"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parsing gh output: %w", err)
	}

	active := make(map[int]bool)
	for _, n := range inProgressReviews(repo.Path) {
		active[n] = true
	}
	// Branch workspaces that were pushed into a PR record their PR number in a
	// git-admin marker (see writeBranchPR). Treat those as active too, so a PR
	// that has since been merged/closed is still recovered below rather than
	// dropping out of the list and reverting to a bare branch row.
	for _, w := range listWorkspaces(repo) {
		if w.Branch != "" && w.PRNumber > 0 {
			active[w.PRNumber] = true
		}
	}

	seen := make(map[int]bool, len(raw))
	prs := make([]pullRequest, 0, len(raw)+len(active))
	for _, r := range raw {
		seen[r.Number] = true
		status := "open"
		if r.Draft {
			status = "draft"
		}
		if hasDoNotMergeLabel(r.Labels) {
			status = "do-not-merge"
		}
		prs = append(prs, pullRequest{
			Number:    r.Number,
			Title:     r.Title,
			Author:    r.User.Login,
			HeadRef:   r.Head.Ref,
			CreatedAt: r.CreatedAt,
			InReview:  active[r.Number],
			Status:    status,
		})
	}

	// Local review folders without a matching open PR are old (merged/closed).
	for n := range active {
		if seen[n] {
			continue
		}
		prs = append(prs, fetchClosedPR(owner, name, n))
	}

	sort.Slice(prs, func(i, j int) bool { return prs[i].Number > prs[j].Number })
	return prs, nil
}

func fetchClosedPR(owner, name string, number int) pullRequest {
	cmd := exec.Command("gh", "api", fmt.Sprintf("repos/%s/%s/pulls/%d", owner, name, number))
	out, err := cmd.Output()
	if err != nil {
		return pullRequest{Number: number, Title: "(unavailable)", InReview: true, Status: "unknown"}
	}
	var r struct {
		Number    int        `json:"number"`
		Title     string     `json:"title"`
		CreatedAt time.Time  `json:"created_at"`
		MergedAt  *time.Time `json:"merged_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return pullRequest{Number: number, Title: "(parse error)", InReview: true, Status: "unknown"}
	}
	status := "closed"
	if r.MergedAt != nil {
		status = "merged"
	}
	return pullRequest{
		Number:    r.Number,
		Title:     r.Title,
		Author:    r.User.Login,
		HeadRef:   r.Head.Ref,
		CreatedAt: r.CreatedAt,
		InReview:  true,
		Status:    status,
	}
}

func reviewPath(repo *Repo, prNumber int) string {
	return filepath.Join(repo.Path, fmt.Sprintf("%s%d", reviewPrefix, prNumber))
}

func removeWorkspace(repo *Repo, path string) error {
	remove := exec.Command("git", "worktree", "remove", "--force", path)
	remove.Dir = repo.Path
	if out, err := remove.CombinedOutput(); err != nil {
		if _, statErr := os.Stat(path); statErr == nil {
			return fmt.Errorf("git worktree remove: %v\n%s", err, strings.TrimSpace(string(out)))
		}
	}
	return os.RemoveAll(path)
}

// sanitizeBranchInput strips characters that can never appear in a git branch
// name (whitespace, control chars, ~ ^ : ? * [ \\). Sequence rules like ".."
// or "@{" are left to validateBranchName.
func sanitizeBranchInput(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("~^:?*[\\", r) {
			return -1
		}
		return r
	}, s)
}

// validateBranchName runs `git check-ref-format --branch` so the user can't
// pick names git itself would refuse later.
func validateBranchName(name string) error {
	if name == "" {
		return fmt.Errorf("branch name required")
	}
	cmd := exec.Command("git", "check-ref-format", "--branch", name)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("invalid branch name: %s", msg)
	}
	return nil
}

// branchExists returns true if name matches either a local branch or a remote
// tracking branch under origin/.
func branchExists(repo *Repo, name string) (bool, error) {
	cmd := exec.Command("git", "-C", repo.Path, "for-each-ref",
		"--format=%(refname:short)",
		"refs/heads/"+name,
		"refs/remotes/origin/"+name,
	)
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("git for-each-ref: %w", err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// branchCommitCount counts commits in the worktree that are ahead of origin/main.
func branchCommitCount(workspacePath string) (int, error) {
	cmd := exec.Command("git", "-C", workspacePath, "rev-list", "--count", "origin/main..HEAD")
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("git rev-list: %w", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse commit count: %w", err)
	}
	return n, nil
}

// startBranch creates a new worktree for branchName, branched off origin/main.
// It fetches origin first so the base is up-to-date.
func startBranch(repo *Repo, branchName string) (string, error) {
	if info, err := os.Stat(repo.Path); err != nil || !info.IsDir() {
		return "", fmt.Errorf("repo path missing: %s", repo.Path)
	}
	path := branchWorkspacePath(repo, branchName)
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("workspace already exists: %s", path)
	}

	fetch := exec.Command("git", "-C", repo.Path, "fetch", "origin")
	if out, err := fetch.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git fetch origin: %v\n%s", err, strings.TrimSpace(string(out)))
	}

	worktree := exec.Command("git", "-C", repo.Path, "worktree", "add", "-b", branchName, path, "origin/main")
	if out, err := worktree.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git worktree add: %v\n%s", err, strings.TrimSpace(string(out)))
	}
	return path, nil
}

func startReview(repo *Repo, prNumber int) (string, error) {
	if info, err := os.Stat(repo.Path); err != nil || !info.IsDir() {
		return "", fmt.Errorf("repo path missing: %s", repo.Path)
	}

	path := reviewPath(repo, prNumber)
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return path, nil
	}

	worktree := exec.Command("git", "worktree", "add", "--detach", path)
	worktree.Dir = repo.Path
	if out, err := worktree.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git worktree add: %v\n%s", err, strings.TrimSpace(string(out)))
	}

	checkout := exec.Command("gh", "pr", "checkout", strconv.Itoa(prNumber))
	checkout.Dir = path
	if out, err := checkout.CombinedOutput(); err != nil {
		return path, fmt.Errorf("gh pr checkout: %v\n%s", err, strings.TrimSpace(string(out)))
	}
	return path, nil
}
