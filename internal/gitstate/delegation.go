package gitstate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DelegationFiles lists the current index paths and the explicitly selected
// untracked files, using the same Git exclusion pathspecs as review.
func DelegationFiles(root string, includes, excludes []string) ([]string, error) {
	args := []string{"ls-files", "-z", "--cached", "--deduplicate", "--", "."}
	for _, pattern := range excludes {
		args = append(args, ":(exclude)"+pattern)
	}
	tracked, err := delegationGit(root, false, args...)
	if err != nil {
		return nil, err
	}
	files := gitPaths(tracked)
	if len(includes) > 0 {
		args[2] = "--others"
		args[3] = "--exclude-standard"
		untracked, err := delegationGit(root, false, args...)
		if err != nil {
			return nil, err
		}
		allowed := gitPaths(untracked)
		for _, name := range includes {
			clean := filepath.ToSlash(filepath.Clean(name))
			if !slices.Contains(allowed, clean) {
				return nil, fmt.Errorf("include %q must be a non-ignored, non-excluded untracked file", name)
			}
			files = append(files, clean)
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

// A disposable repository must not run user-configured Git hooks or filters,
// or inherit a Git environment that points to the caller's repository.
func delegationGit(dir string, isolated bool, args ...string) ([]byte, error) {
	env := slices.DeleteFunc(os.Environ(), func(value string) bool {
		return strings.HasPrefix(value, "GIT_")
	})
	if isolated {
		env = append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		config := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.autocrlf=false",
			"-c", "core.fileMode=true", "-c", "user.name=constulto", "-c", "user.email=constulto@localhost"}
		args = append(config, args...)
	}
	return gitWithEnv(dir, nil, env, args...)
}

func gitPaths(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

// NewDelegationWorkspace snapshots the listed working tree paths in a fresh
// repository without the original Git history, refs, remotes or local config.
func NewDelegationWorkspace(root string, files []string) (*Workspace, error) {
	dir, err := os.MkdirTemp("", "constulto-delegate-")
	if err != nil {
		return nil, err
	}
	w := &Workspace{Dir: dir}
	if err := w.snapshot(root, files); err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}

func (w *Workspace) snapshot(root string, files []string) error {
	for _, name := range files {
		if err := copySnapshotFile(root, w.Dir, name); err != nil {
			return fmt.Errorf("snapshot %q: %w", name, err)
		}
	}
	if _, err := delegationGit(w.Dir, true, "init", "--quiet", "--template="); err != nil {
		return err
	}
	info := filepath.Join(w.Dir, ".git", "info")
	if err := os.MkdirAll(info, 0700); err != nil {
		return err
	}
	// Record working-tree bytes so the patch can apply to the parent worktree
	// even when the repository normally normalizes line endings or uses filters.
	if err := os.WriteFile(filepath.Join(info, "attributes"), []byte("* -text -filter -ident -working-tree-encoding\n"), 0600); err != nil {
		return err
	}
	if _, err := delegationGit(w.Dir, true, "add", "--all", "--force"); err != nil {
		return err
	}
	if _, err := delegationGit(w.Dir, true, "commit", "--quiet", "--allow-empty", "-m", "constulto baseline"); err != nil {
		return err
	}
	baseline, err := delegationGit(w.Dir, true, "rev-parse", "HEAD")
	w.baseline = strings.TrimSpace(string(baseline))
	return err
}

func copySnapshotFile(root, dir, name string) error {
	src := filepath.Join(root, filepath.FromSlash(name))
	dst := filepath.Join(dir, filepath.FromSlash(name))
	parent := filepath.Dir(src)
	resolved, err := filepath.EvalSymlinks(parent)
	if os.IsNotExist(err) {
		return nil // A tracked directory may have been deleted in the working tree.
	}
	if err != nil {
		return err
	}
	if resolved != parent {
		return fmt.Errorf("parent directory is a symbolic link")
	}
	info, err := os.Lstat(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		tgt := filepath.Clean(filepath.Join(filepath.Dir(name), link))
		if filepath.IsAbs(link) || tgt == ".." || strings.HasPrefix(tgt, "../") {
			return fmt.Errorf("symbolic link points outside the workspace")
		}
		return os.Symlink(link, dst)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular file or symbolic link (submodules are unsupported)")
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// ImplementationPatch is a full, applicable patch against the snapshot.
func (w *Workspace) ImplementationPatch(excludes []string) ([]byte, error) {
	if _, err := delegationGit(w.Dir, true, "read-tree", w.baseline); err != nil {
		return nil, err
	}
	args := []string{"add", "--all", "--", "."}
	for _, pattern := range excludes {
		args = append(args, ":(exclude)"+pattern)
	}
	if _, err := delegationGit(w.Dir, true, args...); err != nil {
		return nil, err
	}
	// Git stages an embedded repository as a gitlink. A patch containing
	// that link can apply successfully without restoring any of its files.
	index, err := delegationGit(w.Dir, true, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var nested []string
	for _, entry := range gitPaths(index) {
		meta, name, ok := strings.Cut(entry, "\t")
		if ok && strings.HasPrefix(meta, "160000 ") {
			nested = append(nested, name)
		}
	}
	var nestedErr error
	if len(nested) > 0 {
		if _, err := delegationGit(w.Dir, true, append([]string{"--literal-pathspecs", "update-index", "--force-remove", "--"}, nested...)...); err != nil {
			return nil, err
		}
		nestedErr = fmt.Errorf("patch omitted embedded Git repositories: %q", nested)
	}
	patch, err := delegationGit(w.Dir, true, "diff", "--no-ext-diff", "--no-textconv", "--binary", "--cached", w.baseline, "--")
	return patch, errors.Join(err, nestedErr)
}
