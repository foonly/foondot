package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"foonly.dev/foondot/internal/utils"
)

// Change represents a file modification, addition, deletion, or rename within the git repository.
type Change struct {
	Status  string // M, A, D, R, etc.
	Path    string // Path relative to repo root
	OldPath string // Original path for renames and copies, relative to repo root
}

// Options control how Sync works.
type Options struct {
	// Strategy resolves conflicts when pulling: "manual", "local" or "remote".
	Strategy string
	// DryRun only lists the local changes that would be committed, without
	// pulling, staging, committing or pushing anything.
	DryRun bool
}

// Sync orchestrates the automatic synchronization process for the dotfiles directory.
// It stages local modifications and commits them with a contextual commit message,
// rebases them onto the remote changes, and pushes the result back to the remote
// repository. Without a remote or an upstream branch, it only commits locally.
//
// Local changes are committed before pulling, so that pulling never has to stash
// them, and files that only changed locally are left alone. Programs that watch
// their config files (e.g. a compositor that reloads on change) would otherwise
// see them briefly reset, empty or missing while git rewrites them.
func Sync(dotfilesDir string, opts Options) error {
	if err := checkRepo(dotfilesDir); err != nil {
		return err
	}

	remote, err := planRemote(dotfilesDir)
	if err != nil {
		return err
	}

	if opts.DryRun {
		return showPending(dotfilesDir, remote)
	}

	utils.PrintValue("Checking for changes in", dotfilesDir)

	// 1. Stage all changes before generating the status.
	// This ensures untracked files are included and represented correctly in the porcelain output.
	if err := stageAll(dotfilesDir); err != nil {
		return fmt.Errorf("failed to stage changes: %w", err)
	}

	changes, err := getChanges(dotfilesDir)
	if err != nil {
		return fmt.Errorf("failed to get git status: %w", err)
	}

	if len(changes) == 0 {
		utils.PrintMessage("No local changes to commit.")
	} else {
		// Safety check: Ensure no conflict markers are about to be committed.
		if err := checkConflictMarkers(dotfilesDir, changes); err != nil {
			return err
		}

		// 2. Generate a human-readable commit message based on the staged changes.
		message := generateCommitMessage(dotfilesDir, changes)
		utils.PrintValue("Committing", message)
		if err := commit(dotfilesDir, message); err != nil {
			return fmt.Errorf("failed to commit: %w", err)
		}
	}

	// 3. Pull remote changes, rebasing the local commits onto them to avoid merge commits.
	if !remote.hasUpstream {
		utils.PrintValue("Skipping pull", remote.reason)
	} else {
		hasUpstreamRef, err := pull(dotfilesDir, opts.Strategy)
		if err != nil {
			return err
		}
		remote.pull = hasUpstreamRef
	}

	// 4. Push the local commits to the remote repository.
	if !remote.push {
		utils.PrintValue("Skipping push", remote.reason)
	} else {
		unpushed, err := hasUnpushedCommits(dotfilesDir, remote)
		if err != nil {
			return err
		}
		if !unpushed {
			utils.PrintMessage("Nothing to push.")
		} else {
			utils.PrintMessage("Pushing changes...")
			if err := push(dotfilesDir); err != nil {
				return fmt.Errorf("failed to push: %w", err)
			}
		}
	}

	utils.PrintMessage("Sync completed successfully")
	return nil
}

// hasUnpushedCommits reports whether the current branch has commits that the
// upstream branch doesn't have.
func hasUnpushedCommits(dir string, remote remotePlan) (bool, error) {
	if !hasHEAD(dir) {
		return false, nil
	}
	if !remote.pull {
		// The upstream branch doesn't exist yet, pushing creates it.
		return true, nil
	}
	cmd := exec.Command("git", "rev-list", "--count", "@{upstream}..HEAD")
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return false, fmt.Errorf("failed to compare with the upstream branch: %w", err)
	}
	return strings.TrimSpace(string(out)) != "0", nil
}

// hasHEAD reports whether the current branch has any commits.
func hasHEAD(dir string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", "-q", "HEAD")
	cmd.Dir = dir
	return cmd.Run() == nil
}

// remotePlan says whether sync pulls from and pushes to the remote.
type remotePlan struct {
	// hasUpstream is true when the current branch has an upstream configured,
	// even if the remote-tracking ref has not been fetched or created yet.
	hasUpstream bool
	pull        bool
	push        bool
	// reason explains why pulling or pushing is skipped.
	reason string
}

// planRemote decides whether sync can pull and push:
//   - HEAD must be on a branch, even when there is no remote.
//   - Without any remote, or if the current branch has no upstream branch,
//     sync only commits locally.
//   - If the upstream branch is configured but doesn't exist locally yet, e.g.
//     after cloning an empty repository, sync still fetches before deciding
//     whether there is anything to pull, and pushing creates it if needed.
//
// An error is returned if HEAD is not on a branch, or if git fails.
func planRemote(dir string) (remotePlan, error) {
	cmd := exec.Command("git", "symbolic-ref", "--short", "-q", "HEAD")
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return remotePlan{}, fmt.Errorf("HEAD is not on a branch, check out a branch before syncing: %w", err)
	}
	branch := strings.TrimSpace(string(out))

	cmd = exec.Command("git", "remote")
	cmd.Dir = dir
	out, err = gitOutput(cmd)
	if err != nil {
		return remotePlan{}, fmt.Errorf("failed to list git remotes: %w", err)
	}
	remotes := strings.Fields(string(out))
	if len(remotes) == 0 {
		return remotePlan{reason: "no git remote is configured"}, nil
	}

	hasUpstream, err := hasGitConfig(dir, "branch."+branch+".remote")
	if err == nil && hasUpstream {
		hasUpstream, err = hasGitConfig(dir, "branch."+branch+".merge")
	}
	if err != nil {
		return remotePlan{}, fmt.Errorf("failed to read the upstream branch: %w", err)
	}
	if !hasUpstream {
		remote := "<remote>"
		if len(remotes) == 1 {
			remote = remotes[0]
		}
		return remotePlan{
			reason: fmt.Sprintf("branch %s has no upstream branch, set one with `git push -u %s %s`", branch, remote, branch),
		}, nil
	}

	// The remote-tracking branch only exists once the upstream branch has been fetched or pushed.
	cmd = exec.Command("git", "rev-parse", "--verify", "-q", "@{upstream}")
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		return remotePlan{hasUpstream: true, push: true, reason: "the upstream branch doesn't exist yet"}, nil
	}
	return remotePlan{hasUpstream: true, pull: true, push: true}, nil
}

// hasGitConfig reports whether a git config key is set.
func hasGitConfig(dir, key string) (bool, error) {
	cmd := exec.Command("git", "config", "--get", key)
	cmd.Dir = dir
	_, err := gitOutput(cmd)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		// Exit code 1 means the key isn't set.
		return false, nil
	}
	return err == nil, err
}

// showPending lists the local changes that the next sync would commit,
// without pulling, staging or committing anything. It returns an error if any
// of them contain conflict markers, since sync would refuse to commit them.
func showPending(dir string, remote remotePlan) error {
	changes, err := getChanges(dir, "--untracked-files=all")
	if err != nil {
		return fmt.Errorf("failed to get git status: %w", err)
	}
	var visible []Change
	for _, change := range changes {
		if deletedInWorktree(change.Status) && strings.HasPrefix(change.Status, "A") {
			// Staged, then deleted again: staging everything leaves nothing to commit.
			continue
		}
		visible = append(visible, change)
	}
	if len(visible) == 0 {
		if remote.push {
			unpushed, err := hasUnpushedCommits(dir, remote)
			if err != nil {
				return err
			}
			if unpushed {
				utils.PrintMessage("No uncommitted local changes, but sync would push existing local commits.")
				return nil
			}
		}
		utils.PrintMessage("No local changes to sync.")
		return nil
	}

	if remote.push {
		utils.PrintMessage("Sync would commit and push these local changes (remote changes are not fetched):")
	} else {
		utils.PrintMessage("Sync would commit these local changes, without pushing because " + remote.reason + ":")
	}
	for _, change := range visible {
		switch {
		case deletedInWorktree(change.Status) && change.OldPath != "":
			utils.PrintValue("  Deleted", change.OldPath)
		case change.OldPath != "":
			utils.PrintChange("  Renamed", change.OldPath, change.Path)
		default:
			utils.PrintValue("  "+describeStatus(change.Status), change.Path)
		}
	}

	return checkConflictMarkers(dir, visible)
}

// describeStatus turns a porcelain status code into a word for listing changes,
// describing what staging everything would do.
func describeStatus(status string) string {
	switch {
	case strings.Contains(status, "D"):
		return "Deleted"
	case strings.Contains(status, "?"), strings.HasPrefix(status, "A"), strings.HasPrefix(status, "C"):
		return "Added"
	default:
		return "Modified"
	}
}

// deletedInWorktree reports whether a porcelain status code (with spaces
// trimmed) says the file no longer exists in the working tree.
func deletedInWorktree(status string) bool {
	return strings.HasSuffix(status, "D")
}

// runGit runs a git command and includes git's output in the returned error,
// so failures don't just report "exit status 1".
func runGit(cmd *exec.Cmd) error {
	out, err := cmd.CombinedOutput()
	return gitError(err, out)
}

// gitOutput runs a git command and returns its standard output. Git's error
// output is included in the returned error.
func gitOutput(cmd *exec.Cmd) ([]byte, error) {
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return nil, gitError(err, exitErr.Stderr)
	}
	return out, err
}

// gitError adds git's output to a failed command's error.
func gitError(err error, output []byte) error {
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(string(output)); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}

// checkConflictMarkers returns an error if any modified, added, copied,
// typechanged or renamed file contains git conflict markers, or can't be checked.
func checkConflictMarkers(dir string, changes []Change) error {
	for _, change := range changes {
		// "?" marks untracked files, which only occur in a dry run, before staging.
		if !strings.ContainsAny(change.Status, "MAURTC?") || deletedInWorktree(change.Status) {
			continue
		}
		found, err := utils.ContainsConflictMarkers(filepath.Join(dir, change.Path))
		if err != nil {
			return fmt.Errorf("could not check %s for conflict markers: %w", change.Path, err)
		}
		if found {
			return fmt.Errorf("file %s contains conflict markers. Please resolve manually before syncing", change.Path)
		}
	}
	return nil
}

// checkRepo returns an error unless the directory is the top level of a git work tree.
// A subdirectory isn't enough, since sync stages and commits the whole work tree.
func checkRepo(dir string) error {
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return fmt.Errorf("directory %s is not a git repository: %w", dir, err)
	}
	topLevel := strings.TrimSpace(string(out))
	// Compare resolved paths, git reports the top level with symlinks resolved.
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	resolvedTop, err := filepath.EvalSymlinks(topLevel)
	if err != nil {
		return err
	}
	if resolvedDir != resolvedTop {
		return fmt.Errorf("directory %s is inside the git repository %s, but must be the top level of its own repository", dir, topLevel)
	}
	return nil
}

// isRebasing checks if the repository is currently in the middle of a rebase operation.
// Git is asked for the location of its rebase state, since .git may be a file,
// e.g. in worktrees and submodules.
func isRebasing(dir string) bool {
	cmd := exec.Command("git", "rev-parse", "--git-path", "rebase-merge", "--git-path", "rebase-apply")
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return false
	}
	for statePath := range strings.Lines(string(out)) {
		statePath = strings.TrimSpace(statePath)
		if !filepath.IsAbs(statePath) {
			statePath = filepath.Join(dir, statePath)
		}
		if _, err := os.Stat(statePath); err == nil {
			return true
		}
	}
	return false
}

// getConflictedFiles returns a list of files that currently have merge conflicts.
func getConflictedFiles(dir string) ([]string, error) {
	cmd := exec.Command("git", "diff", "--name-only", "-z", "--diff-filter=U")
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, err
	}
	// With -z, paths are NUL terminated and not quoted.
	var files []string
	for file := range strings.SplitSeq(string(out), "\x00") {
		if file != "" {
			files = append(files, file)
		}
	}
	return files, nil
}

// resolveRebase attempts to resolve a rebase conflict based on the provided strategy.
func resolveRebase(dir string, strategy string) error {
	if strategy == "manual" {
		// Abort rebase to leave the repo in a clean state (as much as possible)
		abortCmd := exec.Command("git", "rebase", "--abort")
		abortCmd.Dir = dir
		if err := runGit(abortCmd); err != nil {
			return fmt.Errorf("sync strategy set to 'manual', but aborting the rebase failed: %w", err)
		}
		return fmt.Errorf("sync strategy set to 'manual'. Aborting rebase")
	}

	// Rebase might involve multiple commits, so we might need to resolve multiple times.
	var continueErr error
	for isRebasing(dir) {
		conflicts, err := getConflictedFiles(dir)
		if err != nil {
			return err
		}
		// Every iteration must resolve at least one conflict, otherwise the rebase
		// stopped for another reason and retrying would loop forever.
		if len(conflicts) == 0 {
			if continueErr != nil {
				return fmt.Errorf("rebase stopped without conflicts: %w", continueErr)
			}
			return fmt.Errorf("rebase stopped without conflicts")
		}

		// During a rebase:
		// --ours (stage 2) is the branch we are rebasing onto (remote/upstream)
		// --theirs (stage 3) is the branch we are moving (local changes)
		checkoutFlag := "--theirs"
		desiredStage := "3"
		if strategy == "remote" {
			checkoutFlag = "--ours"
			desiredStage = "2"
		}

		for _, file := range conflicts {
			utils.PrintValue("Auto-resolving conflict using "+strategy+" version", file)
			hasStage, err := hasConflictStage(dir, file, desiredStage)
			if err != nil {
				return fmt.Errorf("failed to inspect conflict for %s: %w", file, err)
			}
			if !hasStage {
				// The chosen side deleted the file (modify/delete or delete/delete conflict).
				rmCmd := exec.Command("git", "rm", "-f", "--", file)
				rmCmd.Dir = dir
				if err := runGit(rmCmd); err != nil {
					return fmt.Errorf("failed to remove conflicted file %s: %w", file, err)
				}
				continue
			}

			checkoutCmd := exec.Command("git", "checkout", checkoutFlag, "--", file)
			checkoutCmd.Dir = dir
			if err := runGit(checkoutCmd); err != nil {
				return fmt.Errorf("failed to checkout %s version of %s: %w", strategy, file, err)
			}

			addCmd := exec.Command("git", "add", "--", file)
			addCmd.Dir = dir
			if err := runGit(addCmd); err != nil {
				return fmt.Errorf("failed to add resolved file %s: %w", file, err)
			}
		}

		// Continue the rebase. We set GIT_EDITOR=true to avoid opening an editor for commit messages.
		continueCmd := exec.Command("git", "rebase", "--continue")
		continueCmd.Dir = dir
		continueCmd.Env = append(os.Environ(), "GIT_EDITOR=true")
		// Rebase continue fails if there are more conflicts in the next commit,
		// which we handle in the next iteration.
		continueErr = runGit(continueCmd)
	}

	if continueErr != nil {
		return fmt.Errorf("failed to continue rebase: %w", continueErr)
	}
	return nil
}

// hasConflictStage reports whether the given unmerged file has an entry at the
// requested index stage ("2" for ours/remote during rebase, "3" for theirs/local).
func hasConflictStage(dir, file, stage string) (bool, error) {
	cmd := exec.Command("git", "--literal-pathspecs", "ls-files", "-u", "-z", "--", file)
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return false, err
	}
	// Each NUL-terminated entry has the format: "<mode> <object> <stage>\t<path>".
	for entry := range strings.SplitSeq(string(out), "\x00") {
		meta, _, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) >= 3 && fields[2] == stage {
			return true, nil
		}
	}
	return false, nil
}

// getChanges retrieves and parses a list of repository file changes by executing
// 'git status --porcelain -z', with any extra arguments.
func getChanges(dir string, args ...string) ([]Change, error) {
	cmd := exec.Command("git", append([]string{"status", "--porcelain", "-z"}, args...)...)
	cmd.Dir = dir
	output, err := gitOutput(cmd)
	if err != nil {
		return nil, err
	}

	// With -z, entries are NUL terminated and paths are not quoted.
	// Format: "XY PATH", renames and copies are followed by an extra "ORIG_PATH" entry.
	entries := strings.Split(string(output), "\x00")
	var changes []Change

	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 {
			continue
		}
		change := Change{
			Status: strings.TrimSpace(entry[:2]),
			Path:   entry[3:],
		}
		if (entry[0] == 'R' || entry[0] == 'C') && i+1 < len(entries) {
			i++
			change.OldPath = entries[i]
		}
		changes = append(changes, change)
	}

	return changes, nil
}

// pull fetches the upstream branch and brings its new commits into the local
// branch, rebasing local commits onto them to avoid merge commits. Conflicts are
// resolved with the given strategy. It returns true if the upstream branch
// exists after fetching, or false if the remote branch hasn't been created yet.
//
// Only files that differ between the old and the new HEAD are written. A plain
// `git pull --rebase` first checks out the upstream commit and then replays the
// local commits, rewriting every locally changed file twice, even files the
// remote didn't touch. So when local commits have to be rebased, the rebase runs
// in a temporary worktree, and the branch is then moved to the result.
func pull(dir, strategy string) (bool, error) {
	utils.PrintMessage("Pulling changes...")
	fetchCmd := exec.Command("git", "fetch")
	fetchCmd.Dir = dir
	fetchCmd.Stdout = os.Stdout
	fetchCmd.Stderr = os.Stderr
	if err := fetchCmd.Run(); err != nil {
		return false, fmt.Errorf("failed to fetch changes: %w", err)
	}

	cmd := exec.Command("git", "rev-parse", "--verify", "-q", "@{upstream}")
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		utils.PrintValue("Skipping pull", "the upstream branch doesn't exist yet")
		return false, nil
	}
	upstream := strings.TrimSpace(string(out))

	if !hasHEAD(dir) {
		// Nothing committed yet, take the upstream branch as it is.
		return true, fastForward(dir, upstream)
	}

	cmd = exec.Command("git", "rev-list", "--left-right", "--count", "HEAD..."+upstream)
	cmd.Dir = dir
	out, err = gitOutput(cmd)
	if err != nil {
		return true, fmt.Errorf("failed to compare with the upstream branch: %w", err)
	}
	counts := strings.Fields(string(out))
	if len(counts) != 2 {
		return true, fmt.Errorf("unexpected output from git rev-list: %q", out)
	}
	ahead, behind := counts[0], counts[1]

	switch {
	case behind == "0":
		utils.PrintMessage("No remote changes to pull.")
		return true, nil
	case ahead == "0":
		if err := updateBranch(dir, upstream); err != nil {
			return true, fmt.Errorf("failed to pull changes: %w", err)
		}
		return true, nil
	default:
		return true, rebaseOnto(dir, upstream, strategy)
	}
}

// fastForward moves an unborn branch forward to the given commit.
func fastForward(dir, commit string) error {
	cmd := exec.Command("git", "merge", "--ff-only", "-q", commit)
	cmd.Dir = dir
	if err := runGit(cmd); err != nil {
		return fmt.Errorf("failed to pull changes: %w", err)
	}
	return nil
}

// rebaseOnto rebases the local commits onto the upstream commit in a temporary
// worktree, resolving conflicts with the given strategy, and then moves the
// current branch to the result. The dotfiles working tree is only touched once
// the rebase has succeeded, and only for files that differ.
func rebaseOnto(dir, upstream, strategy string) error {
	// Like `git pull --rebase`, leave out commits the upstream branch dropped
	// when it was rewritten. Without a fork point, the merge base is used.
	args := []string{"rebase", "-q", upstream}
	forkCmd := exec.Command("git", "merge-base", "--fork-point", "@{upstream}", "HEAD")
	forkCmd.Dir = dir
	if out, err := forkCmd.Output(); err == nil {
		args = []string{"rebase", "-q", "--onto", upstream, strings.TrimSpace(string(out))}
	}

	tmp, err := os.MkdirTemp("", "foondot-sync-")
	if err != nil {
		return fmt.Errorf("failed to create a temporary directory for the rebase: %w", err)
	}
	defer os.RemoveAll(tmp)
	worktree := filepath.Join(tmp, "worktree")

	addCmd := exec.Command("git", "worktree", "add", "-q", "--detach", worktree, "HEAD")
	addCmd.Dir = dir
	if err := runGit(addCmd); err != nil {
		return fmt.Errorf("failed to create a worktree for the rebase: %w", err)
	}
	defer func() {
		removeCmd := exec.Command("git", "worktree", "remove", "--force", worktree)
		removeCmd.Dir = dir
		if err := runGit(removeCmd); err != nil {
			utils.PrintError("Failed to remove the temporary worktree", err.Error())
		}
	}()

	rebaseCmd := exec.Command("git", args...)
	rebaseCmd.Dir = worktree
	if err := runGit(rebaseCmd); err != nil {
		if !isRebasing(worktree) {
			return fmt.Errorf("failed to pull changes: %w", err)
		}
		utils.PrintValue("Conflicts detected during pull. Applying strategy", strategy)
		if err := resolveRebase(worktree, strategy); err != nil {
			return fmt.Errorf("failed to resolve conflicts: %w. Your changes are committed locally, run `git pull --rebase` in the dotfiles directory to resolve them manually", err)
		}
	}

	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = worktree
	out, err := gitOutput(cmd)
	if err != nil {
		return fmt.Errorf("failed to read the rebased commit: %w", err)
	}

	if err := updateBranch(dir, strings.TrimSpace(string(out))); err != nil {
		return fmt.Errorf("failed to update the dotfiles directory with the rebased commits: %w", err)
	}
	return nil
}

// treeChange represents a single entry from `git diff-tree -r --raw -z --no-renames`.
type treeChange struct {
	oldMode string
	newMode string
	oldOID  string
	newOID  string
	status  string
	path    string
}

// updateBranch moves the current branch and index to target and updates the
// working tree to match. Changed files and symlinks are replaced atomically via
// temporary files and rename(2), rather than git's unlink-then-create checkout,
// so programs watching their config files (e.g. Hyprland) never see a file
// briefly missing (ENOENT) or half-written.
func updateBranch(dir, target string) error {
	changes, err := diffTree(dir, "HEAD", target)
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		return resetKeep(dir, target)
	}
	for _, c := range changes {
		if c.oldMode == "160000" || c.newMode == "160000" {
			// Submodules have their own repositories; let git handle them.
			return resetKeep(dir, target)
		}
	}

	// Like `git reset --keep`, refuse to overwrite any file modified since we committed.
	dirty, err := dirtyTrackedPaths(dir)
	if err != nil {
		return err
	}
	deleted := make(map[string]bool)
	for _, c := range changes {
		if dirty[c.path] {
			return fmt.Errorf("local changes to %s would be overwritten", c.path)
		}
		if c.status == "D" {
			deleted[c.path] = true
		}
	}

	// Refuse to overwrite untracked or ignored files at paths being added.
	for _, c := range changes {
		if c.status != "A" {
			continue
		}
		fullPath := filepath.Join(dir, filepath.FromSlash(c.path))
		info, err := os.Lstat(fullPath)
		if err == nil {
			if info.IsDir() && hasDescendantIn(c.path, deleted) {
				// Directory is being replaced by a file after its tracked contents are deleted.
				continue
			}
			return fmt.Errorf("untracked file %s would be overwritten", c.path)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			if errors.Is(err, syscall.ENOTDIR) && hasAncestorIn(c.path, deleted) {
				// A file at an ancestor path is being deleted so a directory can take its place.
				continue
			}
			return fmt.Errorf("failed to inspect %s: %w", c.path, err)
		}
	}

	// Remove deleted files first so file/directory replacements have a clear path.
	for _, c := range changes {
		if c.status != "D" {
			continue
		}
		fullPath := filepath.Join(dir, filepath.FromSlash(c.path))
		if err := os.Remove(fullPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("failed to remove %s: %w", c.path, err)
		}
		removeEmptyParentDirs(filepath.Dir(fullPath), dir)
	}

	// Atomically write added, modified, and type-changed entries.
	for _, c := range changes {
		if c.status == "D" {
			continue
		}
		fullPath := filepath.Join(dir, filepath.FromSlash(c.path))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			return fmt.Errorf("failed to create directory for %s: %w", c.path, err)
		}
		switch c.newMode {
		case "100644", "100755":
			perm := os.FileMode(0644)
			if c.newMode == "100755" {
				perm = 0755
			}
			if c.status == "M" && c.oldOID == c.newOID {
				if err := os.Chmod(fullPath, perm); err != nil {
					return fmt.Errorf("failed to update mode of %s: %w", c.path, err)
				}
				continue
			}
			data, err := catFileFiltered(dir, c.path, c.newOID)
			if err != nil {
				return fmt.Errorf("failed to read %s from git: %w", c.path, err)
			}
			if err := utils.WriteFileAtomic(fullPath, data, perm); err != nil {
				return fmt.Errorf("failed to write %s: %w", c.path, err)
			}
		case "120000":
			data, err := catFileBlob(dir, c.newOID)
			if err != nil {
				return fmt.Errorf("failed to read symlink %s from git: %w", c.path, err)
			}
			if err := utils.WriteSymlinkAtomic(fullPath, string(data)); err != nil {
				return fmt.Errorf("failed to write symlink %s: %w", c.path, err)
			}
		default:
			return fmt.Errorf("unsupported git file mode %s for %s", c.newMode, c.path)
		}
	}

	// Move the branch ref and update the index without rewriting the working tree.
	resetCmd := exec.Command("git", "reset", "-q", "--mixed", target)
	resetCmd.Dir = dir
	if err := runGit(resetCmd); err != nil {
		return err
	}

	// Best-effort refresh of the index stat cache so subsequent git status calls are fast.
	refreshCmd := exec.Command("git", "update-index", "-q", "--refresh")
	refreshCmd.Dir = dir
	_ = refreshCmd.Run()
	return nil
}

// resetKeep moves the current branch to target using `git reset --keep`.
func resetKeep(dir, target string) error {
	resetCmd := exec.Command("git", "reset", "-q", "--keep", target)
	resetCmd.Dir = dir
	return runGit(resetCmd)
}

// diffTree returns the raw tree differences between two commits without rename detection.
func diffTree(dir, from, to string) ([]treeChange, error) {
	cmd := exec.Command("git", "diff-tree", "-r", "--raw", "-z", "--no-renames", from, to)
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	parts := strings.Split(string(out), "\x00")
	var changes []treeChange
	for i := 0; i+1 < len(parts); i += 2 {
		meta := strings.TrimPrefix(parts[i], ":")
		fields := strings.Fields(meta)
		if len(fields) != 5 {
			return nil, fmt.Errorf("unexpected git diff-tree entry: %q", parts[i])
		}
		changes = append(changes, treeChange{
			oldMode: fields[0],
			newMode: fields[1],
			oldOID:  fields[2],
			newOID:  fields[3],
			status:  fields[4],
			path:    parts[i+1],
		})
	}
	return changes, nil
}

// dirtyTrackedPaths returns the set of tracked paths with staged or unstaged
// modifications relative to HEAD.
func dirtyTrackedPaths(dir string) (map[string]bool, error) {
	cmd := exec.Command("git", "diff", "--name-only", "-z", "HEAD")
	cmd.Dir = dir
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, err
	}
	dirty := make(map[string]bool)
	for path := range strings.SplitSeq(string(out), "\x00") {
		if path != "" {
			dirty[path] = true
		}
	}
	return dirty, nil
}

// catFileFiltered reads a blob with git's clean/smudge and EOL filters applied
// for the given repo-relative path.
func catFileFiltered(dir, path, oid string) ([]byte, error) {
	cmd := exec.Command("git", "cat-file", "--filters", "--path="+path, oid)
	cmd.Dir = dir
	return gitOutput(cmd)
}

// catFileBlob reads raw blob contents without filters (used for symlinks).
func catFileBlob(dir, oid string) ([]byte, error) {
	cmd := exec.Command("git", "cat-file", "blob", oid)
	cmd.Dir = dir
	return gitOutput(cmd)
}

// removeEmptyParentDirs removes empty directories starting at dir and walking up
// until stopAt (which is never removed).
func removeEmptyParentDirs(dir, stopAt string) {
	dir = filepath.Clean(dir)
	stopAt = filepath.Clean(stopAt)
	for dir != stopAt && dir != filepath.Dir(dir) {
		if err := os.Remove(dir); err != nil {
			break
		}
		dir = filepath.Dir(dir)
	}
}

// hasAncestorIn reports whether any proper parent directory of path is in set.
func hasAncestorIn(path string, set map[string]bool) bool {
	for i := strings.IndexByte(path, '/'); i >= 0; {
		if set[path[:i]] {
			return true
		}
		next := strings.IndexByte(path[i+1:], '/')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return false
}

// hasDescendantIn reports whether any path in set is inside dirPath.
func hasDescendantIn(dirPath string, set map[string]bool) bool {
	prefix := dirPath + "/"
	for p := range set {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// stageAll stages all modifications, additions, and deletions in the working directory using 'git add -A'.
func stageAll(dir string) error {
	cmd := exec.Command("git", "add", "-A")
	cmd.Dir = dir
	return runGit(cmd)
}

// commit creates a new git commit containing the currently staged changes, utilizing the provided message.
func commit(dir, message string) error {
	cmd := exec.Command("git", "commit", "-m", message)
	cmd.Dir = dir
	return runGit(cmd)
}

// push uploads local repository commits to the configured upstream remote tracking branch.
func push(dir string) error {
	cmd := exec.Command("git", "push")
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// hasInHEAD verifies if a specific file or directory (key) exists in the latest local commit (HEAD).
func hasInHEAD(dir, key string) bool {
	cmd := exec.Command("git", "--literal-pathspecs", "ls-tree", "HEAD", "--", key)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		// Surface a diagnostic but still return false to match the boolean-only API.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			utils.PrintError("git ls-tree HEAD -- "+key+" failed", strings.TrimSpace(string(exitErr.Stderr)))
		} else {
			utils.PrintErrorCause("git ls-tree HEAD -- "+key+" failed", key, err)
		}
		return false
	}
	return len(strings.TrimSpace(string(out))) > 0
}

// hasInIndex verifies if a specific file or directory (key) is currently tracked in the git index (staging area).
func hasInIndex(dir, key string) bool {
	cmd := exec.Command("git", "--literal-pathspecs", "ls-files", "--", key)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			utils.PrintError("git ls-files -- "+key+" failed", strings.TrimSpace(string(exitErr.Stderr)))
		} else {
			utils.PrintErrorCause("git ls-files -- "+key+" failed", key, err)
		}
		return false
	}
	return len(strings.TrimSpace(string(out))) > 0
}

// generateCommitMessage constructs a human-readable commit message by analyzing the changes.
// It groups modifications by top-level directory or file to summarize additions, updates, and removals.
func generateCommitMessage(dir string, changes []Change) string {
	// Before the first commit there is no HEAD, and everything is added.
	headExists := hasHEAD(dir)

	added := make(map[string]bool)
	updated := make(map[string]bool)
	removed := make(map[string]bool)

	keys := make(map[string]bool)

	for _, c := range changes {
		// Group changes by the top-level directory or file name.
		// Renames count for both the old and the new location.
		keys[strings.Split(c.Path, "/")[0]] = true
		if c.OldPath != "" {
			keys[strings.Split(c.OldPath, "/")[0]] = true
		}
	}

	for key := range keys {
		inHEAD := headExists && hasInHEAD(dir, key)
		inIndex := hasInIndex(dir, key)

		if inHEAD && inIndex {
			updated[key] = true
		} else if inHEAD && !inIndex {
			removed[key] = true
		} else if !inHEAD && inIndex {
			added[key] = true
		}
	}

	var sections []string
	if msg := formatSection("Updated", updated); msg != "" {
		sections = append(sections, msg)
	}
	if msg := formatSection("Added", added); msg != "" {
		sections = append(sections, msg)
	}
	if msg := formatSection("Removed", removed); msg != "" {
		sections = append(sections, msg)
	}

	if len(sections) == 0 {
		return "Sync dotfiles"
	}

	return strings.Join(sections, ", ")
}

// formatSection converts a set of item names into a grammatically correct string list with the given prefix.
// For example: "Updated a, b and c".
func formatSection(prefix string, items map[string]bool) string {
	if len(items) == 0 {
		return ""
	}
	var keys []string
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if len(keys) == 1 {
		return prefix + " " + keys[0]
	}

	last := keys[len(keys)-1]
	rest := keys[:len(keys)-1]
	return prefix + " " + strings.Join(rest, ", ") + " and " + last
}
