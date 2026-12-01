package git

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// isolateGit makes git ignore the user's configuration and gives it an identity.
func isolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	globalConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(globalConfig, nil, 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	t.Setenv("GIT_SEQUENCE_EDITOR", "true")
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "add", "--", name)
	run(t, dir, "commit", "-m", "change "+name)
}

func readFile(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// conflictingClone returns a clone whose pull --rebase stops on a conflict in
// "file": the clone has committed "local" and the remote has "remote".
func conflictingClone(t *testing.T) string {
	t.Helper()
	return conflictingCloneFile(t, "file")
}

// conflictingCloneFile is like conflictingClone, with the conflict in the named file.
func conflictingCloneFile(t *testing.T, name string) string {
	t.Helper()
	isolateGit(t)
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	local := filepath.Join(root, "local")
	other := filepath.Join(root, "other")

	run(t, root, "init", "--bare", "-b", "main", remote)
	run(t, root, "clone", remote, local)
	commitFile(t, local, name, "base\n")
	run(t, local, "push", "-u", "origin", "main")

	run(t, root, "clone", remote, other)
	commitFile(t, other, name, "remote\n")
	run(t, other, "push")

	commitFile(t, local, name, "local\n")

	cmd := exec.Command("git", "pull", "--rebase")
	cmd.Dir = local
	if err := cmd.Run(); err == nil {
		t.Fatal("expected pull to fail with a conflict")
	}
	if !isRebasing(local) {
		t.Fatal("expected repository to be rebasing after conflicting pull")
	}
	return local
}

func TestResolveRebaseManualAbortsInRepo(t *testing.T) {
	local := conflictingClone(t)
	// Run from an unrelated directory to make sure the abort targets the repo.
	t.Chdir(t.TempDir())

	err := resolveRebase(local, "manual")

	if err == nil {
		t.Error("expected manual strategy to return an error")
	}
	if isRebasing(local) {
		t.Error("rebase was not aborted in the dotfiles repository")
	}
	if got := readFile(t, filepath.Join(local, "file")); got != "local\n" {
		t.Errorf("file = %q, want local content restored", got)
	}
}

func TestResolveRebaseLocal(t *testing.T) {
	local := conflictingClone(t)

	if err := resolveRebase(local, "local"); err != nil {
		t.Fatal(err)
	}

	if isRebasing(local) {
		t.Error("still rebasing")
	}
	if got := readFile(t, filepath.Join(local, "file")); got != "local\n" {
		t.Errorf("file = %q, want %q", got, "local\n")
	}
}

func TestResolveRebaseRemote(t *testing.T) {
	local := conflictingClone(t)

	if err := resolveRebase(local, "remote"); err != nil {
		t.Fatal(err)
	}

	if isRebasing(local) {
		t.Error("still rebasing")
	}
	if got := readFile(t, filepath.Join(local, "file")); got != "remote\n" {
		t.Errorf("file = %q, want %q", got, "remote\n")
	}
}

func TestResolveRebaseContinueFails(t *testing.T) {
	local := conflictingClone(t)
	// Without a git identity, every `rebase --continue` fails to commit while
	// leaving no conflicted files behind.
	run(t, local, "config", "user.useConfigOnly", "true")
	for _, env := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		os.Unsetenv(env)
	}

	done := make(chan error, 1)
	go func() { done <- resolveRebase(local, "local") }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("expected an error when rebase --continue keeps failing")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("resolveRebase did not return")
	}
}

func TestResolveRebaseUnusualFilenames(t *testing.T) {
	for _, name := range []string{"--ours", "-f", "ä file"} {
		t.Run(name, func(t *testing.T) {
			local := conflictingCloneFile(t, name)

			if err := resolveRebase(local, "local"); err != nil {
				t.Fatal(err)
			}

			if isRebasing(local) {
				t.Error("still rebasing")
			}
			if got := readFile(t, filepath.Join(local, name)); got != "local\n" {
				t.Errorf("file = %q, want %q", got, "local\n")
			}
		})
	}
}

func TestGetChanges(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	run(t, dir, "init", "-b", "main")
	commitFile(t, dir, "modified", "1\n")
	commitFile(t, dir, "old name", "same\n")
	commitFile(t, dir, "deleted", "1\n")

	for name, content := range map[string]string{"modified": "2\n", "ä added": "new\n", " leading": "x\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run(t, dir, "mv", "old name", "new name")
	run(t, dir, "rm", "-q", "deleted")
	run(t, dir, "add", "-A")

	changes, err := getChanges(dir)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]Change{
		" leading": {Status: "A", Path: " leading"},
		"deleted":  {Status: "D", Path: "deleted"},
		"modified": {Status: "M", Path: "modified"},
		"new name": {Status: "R", Path: "new name", OldPath: "old name"},
		"ä added":  {Status: "A", Path: "ä added"},
	}
	if len(changes) != len(want) {
		t.Fatalf("got %d changes %+v, want %d", len(changes), changes, len(want))
	}
	for _, c := range changes {
		if w, ok := want[c.Path]; !ok || c != w {
			t.Errorf("unexpected change %+v", c)
		}
	}
}

func TestCheckConflictMarkers(t *testing.T) {
	dir := t.TempDir()
	name := "ä file"
	conflict := "<<<<<<< HEAD\na\n=======\nb\n>>>>>>> 1234abc\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(conflict), 0644); err != nil {
		t.Fatal(err)
	}

	if err := checkConflictMarkers(dir, []Change{{Status: "A", Path: name}}); err == nil {
		t.Error("expected conflict markers to be detected")
	}
	if err := checkConflictMarkers(dir, []Change{{Status: "M", Path: "missing"}}); err == nil {
		t.Error("expected an error for a file that can't be checked")
	}
	if err := checkConflictMarkers(dir, []Change{{Status: "D", Path: "missing"}}); err != nil {
		t.Errorf("deleted files should not be checked: %v", err)
	}
	for _, status := range []string{"T", "C"} {
		if err := checkConflictMarkers(dir, []Change{{Status: status, Path: name}}); err == nil {
			t.Errorf("status %q: expected conflict markers to be detected", status)
		}
	}
}

func TestCommitErrorIncludesGitMessage(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	run(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := stageAll(dir); err != nil {
		t.Fatal(err)
	}
	// Without a git identity the commit fails.
	run(t, dir, "config", "user.useConfigOnly", "true")
	for _, env := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		os.Unsetenv(env)
	}

	err := commit(dir, "message")

	if err == nil {
		t.Fatal("expected commit to fail")
	}
	if !strings.Contains(err.Error(), "no email was given") {
		t.Errorf("error %q doesn't include git's message", err)
	}
}

func TestGitOutputErrorIncludesStderr(t *testing.T) {
	isolateGit(t)
	// Not a repository, so git status fails.
	_, err := getChanges(t.TempDir())

	if err == nil {
		t.Fatal("expected an error outside a repository")
	}
	if !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("error %q doesn't include git's message", err)
	}
}

func TestCheckRepo(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	run(t, root, "init", "-q", "-b", "main", repo)
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	notRepo := filepath.Join(root, "plain")
	if err := os.Mkdir(notRepo, 0755); err != nil {
		t.Fatal(err)
	}

	if err := checkRepo(repo); err != nil {
		t.Errorf("top level: unexpected error %v", err)
	}
	if err := checkRepo(link); err != nil {
		t.Errorf("symlink to top level: unexpected error %v", err)
	}
	if err := checkRepo(sub); err == nil {
		t.Error("subdirectory: expected an error")
	}
	if err := checkRepo(notRepo); err == nil {
		t.Error("not a repository: expected an error")
	}
}

func TestIsRebasingWorktree(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	run(t, root, "init", "-q", "-b", "main", repo)
	commitFile(t, repo, "a", "1\n")
	commitFile(t, repo, "b", "2\n")
	worktree := filepath.Join(root, "worktree")
	run(t, repo, "worktree", "add", "-q", "-b", "other", worktree)

	if isRebasing(worktree) {
		t.Fatal("worktree reported as rebasing before starting a rebase")
	}

	// In a worktree, .git is a file, and the rebase state lives in the main repository.
	cmd := exec.Command("git", "rebase", "--exec", "false", "HEAD~1")
	cmd.Dir = worktree
	if err := cmd.Run(); err == nil {
		t.Fatal("expected rebase to stop")
	}

	if !isRebasing(worktree) {
		t.Error("rebase in worktree not detected")
	}
	if isRebasing(repo) {
		t.Error("main repository reported as rebasing")
	}
	run(t, worktree, "rebase", "--abort")
}

// syncedClone returns a clone with one pushed commit, and its bare remote.
func syncedClone(t *testing.T) (local string, remote string) {
	t.Helper()
	isolateGit(t)
	root := t.TempDir()
	remote = filepath.Join(root, "remote.git")
	local = filepath.Join(root, "dotfiles")
	run(t, root, "init", "-q", "--bare", "-b", "main", remote)
	run(t, root, "clone", "-q", remote, local)
	if err := os.MkdirAll(filepath.Join(local, "sway"), 0755); err != nil {
		t.Fatal(err)
	}
	commitFile(t, local, "sway/config", "1\n")
	run(t, local, "push", "-q", "-u", "origin", "main")
	return local, remote
}

func writeTestFile(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestSyncPushesChanges(t *testing.T) {
	local, remote := syncedClone(t)
	writeTestFile(t, filepath.Join(local, "sway", "config"), "2\n")
	writeTestFile(t, filepath.Join(local, "bashrc"), "new\n")

	if err := Sync(local, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	if got := run(t, remote, "log", "-1", "--format=%s"); got != "Updated sway, Added bashrc\n" {
		t.Errorf("pushed commit message = %q", got)
	}
	if got := run(t, local, "status", "--porcelain"); got != "" {
		t.Errorf("working tree not clean after sync:\n%s", got)
	}
}

func TestSyncWithoutChanges(t *testing.T) {
	local, remote := syncedClone(t)
	before := run(t, remote, "rev-parse", "HEAD")

	if err := Sync(local, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	if after := run(t, remote, "rev-parse", "HEAD"); after != before {
		t.Error("sync without changes created a commit")
	}
}

func TestSyncPullsRemoteChanges(t *testing.T) {
	local, remote := syncedClone(t)
	other := filepath.Join(t.TempDir(), "other")
	run(t, filepath.Dir(other), "clone", "-q", remote, other)
	commitFile(t, other, "remote-file", "x\n")
	run(t, other, "push", "-q")

	if err := Sync(local, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(local, "remote-file")); err != nil {
		t.Errorf("remote change not pulled: %v", err)
	}
}

// pushFromOtherClone commits a file in another clone of remote and pushes it.
func pushFromOtherClone(t *testing.T, remote, name, content string) {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	run(t, filepath.Dir(other), "clone", "-q", remote, other)
	if dir := filepath.Dir(filepath.Join(other, name)); dir != other {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	commitFile(t, other, name, content)
	run(t, other, "push", "-q")
}

func TestSyncKeepsLocallyChangedFiles(t *testing.T) {
	local, remote := syncedClone(t)
	file := filepath.Join(local, "sway", "config")
	writeTestFile(t, file, "2\n")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	pushFromOtherClone(t, remote, "remote-file", "x\n")

	if err := Sync(local, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	// Rebasing in place would replace the file twice, through its old content.
	after, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("a file only changed locally was rewritten during sync")
	}
	if got := readFile(t, file); got != "2\n" {
		t.Errorf("file = %q, want local content", got)
	}
	if _, err := os.Stat(filepath.Join(local, "remote-file")); err != nil {
		t.Errorf("remote change not pulled: %v", err)
	}
	if got := run(t, remote, "log", "--format=%s", "main"); got != "Updated sway\nchange remote-file\nchange sway/config\n" {
		t.Errorf("remote history = %q, want the local commit rebased onto the remote one", got)
	}
	if got := run(t, local, "status", "--porcelain"); got != "" {
		t.Errorf("working tree not clean after sync:\n%s", got)
	}
	if got := run(t, local, "worktree", "list", "--porcelain"); strings.Count(got, "worktree ") != 1 {
		t.Errorf("temporary worktree left behind:\n%s", got)
	}
}

func TestSyncConflictStrategies(t *testing.T) {
	for strategy, want := range map[string]string{"local": "local\n", "remote": "remote\n"} {
		t.Run(strategy, func(t *testing.T) {
			local, remote := syncedClone(t)
			pushFromOtherClone(t, remote, "sway/config", "remote\n")
			writeTestFile(t, filepath.Join(local, "sway", "config"), "local\n")

			if err := Sync(local, Options{Strategy: strategy}); err != nil {
				t.Fatal(err)
			}

			if got := readFile(t, filepath.Join(local, "sway", "config")); got != want {
				t.Errorf("file = %q, want %q", got, want)
			}
			if got := run(t, remote, "show", "main:sway/config"); got != want {
				t.Errorf("pushed file = %q, want %q", got, want)
			}
			if isRebasing(local) {
				t.Error("still rebasing")
			}
		})
	}
}

func TestSyncConflictManual(t *testing.T) {
	local, remote := syncedClone(t)
	pushFromOtherClone(t, remote, "sway/config", "remote\n")
	remoteBefore := run(t, remote, "rev-parse", "main")
	file := filepath.Join(local, "sway", "config")
	writeTestFile(t, file, "local\n")

	err := Sync(local, Options{Strategy: "manual"})

	if err == nil || !strings.Contains(err.Error(), "manual") {
		t.Errorf("got %v, want an error about the manual strategy", err)
	}
	if got := readFile(t, file); got != "local\n" {
		t.Errorf("file = %q, want local content kept", got)
	}
	if isRebasing(local) {
		t.Error("dotfiles repository left rebasing")
	}
	if got := run(t, local, "status", "--porcelain"); got != "" {
		t.Errorf("local changes not committed:\n%s", got)
	}
	if got := run(t, remote, "rev-parse", "main"); got != remoteBefore {
		t.Error("pushed despite the conflict")
	}
	if got := run(t, local, "worktree", "list", "--porcelain"); strings.Count(got, "worktree ") != 1 {
		t.Errorf("temporary worktree left behind:\n%s", got)
	}
}

func TestSyncPushesEarlierCommits(t *testing.T) {
	local, remote := syncedClone(t)
	// Committed, but not pushed, e.g. after a sync that failed to push.
	commitFile(t, local, "bashrc", "1\n")

	if err := Sync(local, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	if got, want := run(t, remote, "rev-parse", "main"), run(t, local, "rev-parse", "HEAD"); got != want {
		t.Errorf("remote is at %s, want local HEAD %s", got, want)
	}
}

func TestSyncRefusesConflictMarkers(t *testing.T) {
	local, remote := syncedClone(t)
	before := run(t, remote, "rev-parse", "HEAD")
	writeTestFile(t, filepath.Join(local, "sway", "config"), "<<<<<<< HEAD\na\n=======\nb\n>>>>>>> 1234abc\n")

	err := Sync(local, Options{Strategy: "manual"})

	if err == nil || !strings.Contains(err.Error(), "conflict markers") {
		t.Errorf("got %v, want a conflict marker error", err)
	}
	if after := run(t, remote, "rev-parse", "HEAD"); after != before {
		t.Error("file with conflict markers was pushed")
	}
}

func TestSyncNotARepository(t *testing.T) {
	isolateGit(t)
	if err := Sync(t.TempDir(), Options{Strategy: "manual"}); err == nil {
		t.Error("expected an error outside a repository")
	}
}

func TestSyncDryRun(t *testing.T) {
	local, remote := syncedClone(t)
	commitFile(t, local, "old name", "same\n")
	run(t, local, "push", "-q")
	remoteBefore := run(t, remote, "rev-parse", "HEAD")
	localBefore := run(t, local, "rev-parse", "HEAD")
	writeTestFile(t, filepath.Join(local, "sway", "config"), "2\n")
	writeTestFile(t, filepath.Join(local, "secret"), "token\n")
	run(t, local, "mv", "old name", "new name")
	statusBefore := run(t, local, "status", "--porcelain")

	if err := Sync(local, Options{Strategy: "manual", DryRun: true}); err != nil {
		t.Fatal(err)
	}

	if got := run(t, local, "status", "--porcelain"); got != statusBefore {
		t.Errorf("dry run changed the working tree or index:\n%s\nwant:\n%s", got, statusBefore)
	}
	if run(t, local, "rev-parse", "HEAD") != localBefore || run(t, remote, "rev-parse", "HEAD") != remoteBefore {
		t.Error("dry run created or pushed a commit")
	}
}

func TestSyncDryRunReportsConflictMarkers(t *testing.T) {
	local, _ := syncedClone(t)
	// An untracked file, which a real sync would stage and then refuse.
	writeTestFile(t, filepath.Join(local, "new"), "<<<<<<< HEAD\na\n=======\nb\n>>>>>>> 1234abc\n")

	err := Sync(local, Options{Strategy: "manual", DryRun: true})

	if err == nil || !strings.Contains(err.Error(), "conflict markers") {
		t.Errorf("got %v, want a conflict marker error", err)
	}
}

func TestDescribeStatus(t *testing.T) {
	for status, want := range map[string]string{
		"??": "Added", "A": "Added", "AM": "Added",
		"M": "Modified", "MM": "Modified",
		"D": "Deleted", "AD": "Deleted", "MD": "Deleted",
	} {
		if got := describeStatus(status); got != want {
			t.Errorf("%q: got %s, want %s", status, got, want)
		}
	}
}

func TestSyncDryRunStagedThenDeleted(t *testing.T) {
	local, _ := syncedClone(t)
	// Staged with conflict markers, then deleted: there is nothing left to check.
	file := filepath.Join(local, "gone")
	writeTestFile(t, file, "<<<<<<< HEAD\na\n=======\nb\n>>>>>>> 1234abc\n")
	run(t, local, "add", "gone")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	run(t, local, "rm", "-q", "--cached", "sway/config")

	if err := Sync(local, Options{Strategy: "manual", DryRun: true}); err != nil {
		t.Errorf("unexpected error %v", err)
	}
}

// branchExists reports whether a branch exists in a repository.
func branchExists(dir, branch string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", "-q", "refs/heads/"+branch)
	cmd.Dir = dir
	return cmd.Run() == nil
}

func TestSyncWithoutRemote(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "main")
	writeTestFile(t, filepath.Join(dir, "bashrc"), "1\n")

	// The first sync happens before any commit exists.
	if err := Sync(dir, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "bashrc"), "2\n")
	if err := Sync(dir, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	if got := run(t, dir, "log", "--format=%s"); got != "Updated bashrc\nAdded bashrc\n" {
		t.Errorf("commits = %q", got)
	}
}

func TestSyncWithoutUpstream(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	dir := filepath.Join(root, "dotfiles")
	run(t, root, "init", "-q", "--bare", "-b", "main", remote)
	run(t, root, "init", "-q", "-b", "main", dir)
	run(t, dir, "remote", "add", "origin", remote)
	writeTestFile(t, filepath.Join(dir, "bashrc"), "1\n")

	plan, err := planRemote(dir)
	if err != nil {
		t.Fatal(err)
	}
	if plan.pull || plan.push || !strings.Contains(plan.reason, "git push -u origin main") {
		t.Errorf("plan = %+v, want no pull or push, with a hint to set the upstream", plan)
	}

	if err := Sync(dir, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	if got := run(t, dir, "log", "--format=%s"); got != "Added bashrc\n" {
		t.Errorf("commits = %q", got)
	}
	if branchExists(remote, "main") {
		t.Error("pushed without an upstream branch")
	}
}

func TestSyncToEmptyRemote(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	dir := filepath.Join(root, "dotfiles")
	run(t, root, "init", "-q", "--bare", "-b", "main", remote)
	// Cloning an empty repository sets the upstream branch, which doesn't exist yet.
	run(t, root, "clone", "-q", remote, dir)
	writeTestFile(t, filepath.Join(dir, "bashrc"), "1\n")

	if err := Sync(dir, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}

	if got := run(t, remote, "log", "--format=%s", "main"); got != "Added bashrc\n" {
		t.Errorf("pushed commits = %q", got)
	}
	// Now that the upstream branch exists, the next sync pulls as well.
	if plan, err := planRemote(dir); err != nil || !plan.pull || !plan.push {
		t.Errorf("plan after first push = %+v, %v, want pull and push", plan, err)
	}
}

func TestSyncDetachedHead(t *testing.T) {
	local, _ := syncedClone(t)
	run(t, local, "checkout", "-q", "--detach")
	writeTestFile(t, filepath.Join(local, "bashrc"), "1\n")

	err := Sync(local, Options{Strategy: "manual"})

	if err == nil || !strings.Contains(err.Error(), "not on a branch") {
		t.Errorf("got %v, want an error about HEAD not being on a branch", err)
	}
}

func TestSyncDryRunWithoutRemote(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "main")
	writeTestFile(t, filepath.Join(dir, "bashrc"), "1\n")

	out := captureOutput(t, func() {
		if err := Sync(dir, Options{Strategy: "manual", DryRun: true}); err != nil {
			t.Error(err)
		}
	})

	if !strings.Contains(out, "without pushing because no git remote is configured") {
		t.Errorf("dry run output doesn't say it won't push:\n%s", out)
	}
}

func TestGenerateCommitMessageBeforeFirstCommit(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "main")
	writeTestFile(t, filepath.Join(dir, "bashrc"), "1\n")
	run(t, dir, "add", "-A")

	var message string
	out := captureOutput(t, func() {
		message = generateCommitMessage(dir, []Change{{Status: "A", Path: "bashrc"}})
	})

	if message != "Added bashrc" {
		t.Errorf("message = %q", message)
	}
	if out != "" {
		t.Errorf("unexpected output before the first commit:\n%s", out)
	}
}

func TestSyncConflictModifyDelete(t *testing.T) {
	t.Run("remote deletes, local modifies, strategy remote", func(t *testing.T) {
		local, remote := syncedClone(t)
		other := filepath.Join(t.TempDir(), "other")
		run(t, filepath.Dir(other), "clone", "-q", remote, other)
		run(t, other, "rm", "-q", "sway/config")
		run(t, other, "commit", "-q", "-m", "delete config")
		run(t, other, "push", "-q")

		writeTestFile(t, filepath.Join(local, "sway", "config"), "local edit\n")

		if err := Sync(local, Options{Strategy: "remote"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(local, "sway", "config")); !os.IsNotExist(err) {
			t.Errorf("expected sway/config to be deleted, stat err = %v", err)
		}
	})

	t.Run("local deletes, remote modifies, strategy local", func(t *testing.T) {
		local, remote := syncedClone(t)
		pushFromOtherClone(t, remote, "sway/config", "remote edit\n")
		if err := os.Remove(filepath.Join(local, "sway", "config")); err != nil {
			t.Fatal(err)
		}

		if err := Sync(local, Options{Strategy: "local"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(local, "sway", "config")); !os.IsNotExist(err) {
			t.Errorf("expected sway/config to be deleted, stat err = %v", err)
		}
		if out := run(t, remote, "ls-tree", "-r", "--name-only", "main"); strings.Contains(out, "sway/config") {
			t.Errorf("expected sway/config to be deleted on remote, tree:\n%s", out)
		}
	})

	t.Run("remote deletes, local modifies, strategy local", func(t *testing.T) {
		local, remote := syncedClone(t)
		other := filepath.Join(t.TempDir(), "other")
		run(t, filepath.Dir(other), "clone", "-q", remote, other)
		run(t, other, "rm", "-q", "sway/config")
		run(t, other, "commit", "-q", "-m", "delete config")
		run(t, other, "push", "-q")

		writeTestFile(t, filepath.Join(local, "sway", "config"), "local edit\n")

		if err := Sync(local, Options{Strategy: "local"}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(local, "sway", "config")); got != "local edit\n" {
			t.Errorf("file = %q, want local edit", got)
		}
		if got := run(t, remote, "show", "main:sway/config"); got != "local edit\n" {
			t.Errorf("remote file = %q, want local edit", got)
		}
	})
}

func TestSyncUnfetchedUpstream(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	local := filepath.Join(root, "dotfiles")
	other := filepath.Join(root, "other")
	run(t, root, "init", "-q", "--bare", "-b", "main", remote)
	// Clone while remote is still empty, so @{upstream} doesn't exist locally yet.
	run(t, root, "clone", "-q", remote, local)
	// Another machine pushes initial commits to the remote.
	run(t, root, "clone", "-q", remote, other)
	commitFile(t, other, "bashrc", "from other\n")
	run(t, other, "push", "-q", "-u", "origin", "main")

	if err := Sync(local, Options{Strategy: "manual"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(local, "bashrc")); got != "from other\n" {
		t.Errorf("bashrc = %q, want commits fetched from remote", got)
	}
}

func TestSyncDetachedHeadWithoutRemote(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "main")
	commitFile(t, dir, "a", "1\n")
	run(t, dir, "checkout", "-q", "--detach")
	writeTestFile(t, filepath.Join(dir, "a"), "2\n")

	err := Sync(dir, Options{Strategy: "manual"})
	if err == nil || !strings.Contains(err.Error(), "not on a branch") {
		t.Errorf("got %v, want an error about HEAD not being on a branch", err)
	}
}

func TestSyncDryRunUnpushedCommits(t *testing.T) {
	local, _ := syncedClone(t)
	commitFile(t, local, "bashrc", "1\n")

	out := captureOutput(t, func() {
		if err := Sync(local, Options{Strategy: "manual", DryRun: true}); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "would push existing local commits") {
		t.Errorf("dry run output doesn't report unpushed commits:\n%s", out)
	}
}

func TestSyncDryRunOnlyStagedThenDeleted(t *testing.T) {
	local, _ := syncedClone(t)
	file := filepath.Join(local, "gone")
	writeTestFile(t, file, "temp\n")
	run(t, local, "add", "gone")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	out := captureOutput(t, func() {
		if err := Sync(local, Options{Strategy: "manual", DryRun: true}); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "No local changes to sync.") {
		t.Errorf("expected no local changes message, got:\n%s", out)
	}
}

func TestSyncPullReplacesFilesAtomically(t *testing.T) {
	for _, tc := range []struct {
		name       string
		localEdit  bool
	}{
		{name: "fast-forward", localEdit: false},
		{name: "rebase", localEdit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, remote := syncedClone(t)
			file := filepath.Join(local, "hypr", "hyprland.lua")
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			oldContent := strings.Repeat("-- old config line\n", 200)
			newContent := strings.Repeat("-- new config line\n", 200)
			writeTestFile(t, file, oldContent)
			if err := Sync(local, Options{Strategy: "manual"}); err != nil {
				t.Fatal(err)
			}

			for i := range 5 {
				next := fmt.Sprintf("%s-- rev %d\n", newContent, i)
				pushFromOtherClone(t, remote, "hypr/hyprland.lua", next)
				if tc.localEdit {
					writeTestFile(t, filepath.Join(local, "other"), fmt.Sprintf("local %d\n", i))
				}

				stop := make(chan struct{})
				errCh := make(chan error, 1)
				var wg sync.WaitGroup
				wg.Add(1)
				go func(prev, want string) {
					defer wg.Done()
					for {
						select {
						case <-stop:
							return
						default:
							data, err := os.ReadFile(file)
							if err != nil {
								select {
								case errCh <- fmt.Errorf("read failed during sync: %w", err):
								default:
								}
								return
							}
							got := string(data)
							if got != prev && got != want {
								select {
								case errCh <- fmt.Errorf("saw partial content (len=%d)", len(got)):
								default:
								}
								return
							}
						}
					}
				}(oldContent, next)

				syncErr := Sync(local, Options{Strategy: "manual"})
				close(stop)
				wg.Wait()

				if syncErr != nil {
					t.Fatal(syncErr)
				}
				select {
				case err := <-errCh:
					t.Fatal(err)
				default:
				}
				if got := readFile(t, file); got != next {
					t.Fatalf("file content mismatch after sync")
				}
				if got := run(t, local, "status", "--porcelain"); got != "" {
					t.Fatalf("working tree not clean after sync:\n%s", got)
				}
				oldContent = next
			}
		})
	}
}

func TestUpdateBranchEdgeCases(t *testing.T) {
	t.Run("mode only change preserves inode", func(t *testing.T) {
		local, remote := syncedClone(t)
		other := filepath.Join(t.TempDir(), "other")
		run(t, filepath.Dir(other), "clone", "-q", remote, other)
		run(t, other, "update-index", "--chmod=+x", "sway/config")
		run(t, other, "commit", "-q", "-m", "make executable")
		run(t, other, "push", "-q")

		file := filepath.Join(local, "sway", "config")
		before, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}

		if err := Sync(local, Options{Strategy: "manual"}); err != nil {
			t.Fatal(err)
		}

		after, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, after) {
			t.Error("mode-only change replaced the file instead of chmod in place")
		}
		if after.Mode().Perm()&0111 == 0 {
			t.Errorf("mode = %v, want executable bit set", after.Mode().Perm())
		}
		if got := run(t, local, "status", "--porcelain"); got != "" {
			t.Errorf("working tree not clean:\n%s", got)
		}
	})

	t.Run("symlinks and typechanges", func(t *testing.T) {
		local, remote := syncedClone(t)
		other := filepath.Join(t.TempDir(), "other")
		run(t, filepath.Dir(other), "clone", "-q", remote, other)
		if err := os.Symlink("sway/config", filepath.Join(other, "link")); err != nil {
			t.Fatal(err)
		}
		run(t, other, "add", "link")
		run(t, other, "commit", "-q", "-m", "add link")
		run(t, other, "push", "-q")

		if err := Sync(local, Options{Strategy: "manual"}); err != nil {
			t.Fatal(err)
		}
		if got, err := os.Readlink(filepath.Join(local, "link")); err != nil || got != "sway/config" {
			t.Fatalf("link = %q, %v, want sway/config", got, err)
		}

		// Replace symlink with a regular file on remote.
		if err := os.Remove(filepath.Join(other, "link")); err != nil {
			t.Fatal(err)
		}
		commitFile(t, other, "link", "now a file\n")
		run(t, other, "push", "-q")

		if err := Sync(local, Options{Strategy: "manual"}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(local, "link")); got != "now a file\n" {
			t.Fatalf("link file = %q, want regular file content", got)
		}
		if got := run(t, local, "status", "--porcelain"); got != "" {
			t.Errorf("working tree not clean:\n%s", got)
		}
	})

	t.Run("file and directory swap", func(t *testing.T) {
		local, remote := syncedClone(t)
		other := filepath.Join(t.TempDir(), "other")
		run(t, filepath.Dir(other), "clone", "-q", remote, other)
		commitFile(t, other, "swap", "file\n")
		run(t, other, "push", "-q")
		if err := Sync(local, Options{Strategy: "manual"}); err != nil {
			t.Fatal(err)
		}

		// Replace file "swap" with directory "swap/child".
		run(t, other, "rm", "-q", "swap")
		if err := os.MkdirAll(filepath.Join(other, "swap"), 0755); err != nil {
			t.Fatal(err)
		}
		commitFile(t, other, "swap/child", "inside dir\n")
		run(t, other, "push", "-q")
		if err := Sync(local, Options{Strategy: "manual"}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(local, "swap", "child")); got != "inside dir\n" {
			t.Fatalf("swap/child = %q", got)
		}

		// Replace directory "swap/child" back with file "swap".
		run(t, other, "rm", "-q", "swap/child")
		commitFile(t, other, "swap", "back to file\n")
		run(t, other, "push", "-q")
		if err := Sync(local, Options{Strategy: "manual"}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(local, "swap")); got != "back to file\n" {
			t.Fatalf("swap = %q", got)
		}
		if got := run(t, local, "status", "--porcelain"); got != "" {
			t.Errorf("working tree not clean:\n%s", got)
		}
	})

	t.Run("refuses to overwrite dirty tracked file", func(t *testing.T) {
		local, remote := syncedClone(t)
		pushFromOtherClone(t, remote, "sway/config", "remote\n")
		run(t, local, "fetch", "-q")
		upstream := strings.TrimSpace(run(t, local, "rev-parse", "@{upstream}"))
		// Simulate a concurrent edit made after committing.
		writeTestFile(t, filepath.Join(local, "sway", "config"), "concurrent edit\n")

		err := updateBranch(local, upstream)
		if err == nil || !strings.Contains(err.Error(), "would be overwritten") {
			t.Fatalf("got %v, want overwrite protection error", err)
		}
		if got := readFile(t, filepath.Join(local, "sway", "config")); got != "concurrent edit\n" {
			t.Errorf("local edit was clobbered: %q", got)
		}
	})

	t.Run("refuses to overwrite untracked file", func(t *testing.T) {
		local, remote := syncedClone(t)
		pushFromOtherClone(t, remote, "ignored.conf", "remote\n")
		run(t, local, "fetch", "-q")
		upstream := strings.TrimSpace(run(t, local, "rev-parse", "@{upstream}"))
		writeTestFile(t, filepath.Join(local, "ignored.conf"), "local untracked\n")

		err := updateBranch(local, upstream)
		if err == nil || !strings.Contains(err.Error(), "untracked file") {
			t.Fatalf("got %v, want untracked file protection error", err)
		}
		if got := readFile(t, filepath.Join(local, "ignored.conf")); got != "local untracked\n" {
			t.Errorf("untracked file was clobbered: %q", got)
		}
	})
}

// captureOutput runs f and returns what it wrote to standard output and error.
func captureOutput(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()

	f()

	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
