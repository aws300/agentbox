package boxd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
)

// rel maps a caller's path to a path relative to the workspace root. An
// absolute path must lie inside the root; a relative one is taken from the
// root. Symbolic links are not resolved here: every file operation goes
// through os.Root, which refuses a path that leaves the root through one.
func (d *Daemon) rel(path string) (string, error) {
	if strings.ContainsRune(path, 0) {
		return "", errOutside
	}

	if path == "" {
		return ".", nil
	}

	clean := filepath.Clean(path)

	if filepath.IsAbs(clean) {
		if clean == d.rootPath {
			return ".", nil
		}

		rest, ok := strings.CutPrefix(clean, d.rootPath+string(filepath.Separator))
		if !ok {
			return "", errOutside
		}

		clean = rest
	}

	if !filepath.IsLocal(clean) && clean != "." {
		return "", errOutside
	}

	return clean, nil
}

// extraRoot is a directory outside the workspace that the file interfaces
// may read a regular file from and remove one in (Config.ExtraRoots).
type extraRoot struct {
	// paths are the names a caller may use for it: as configured, and what
	// that resolves to when it is a symbolic link.
	paths []string
	root  *os.Root
}

// protectedPaths may not be, contain or lie in an extra root: the kernel's
// file systems, devices, runtime state, the system and its configuration,
// and the home directories with what programs keep there (keys, tokens).
var protectedPaths = []string{
	"/proc", "/sys", "/dev", "/run", "/var/run", "/etc", "/boot", "/root", "/home",
	"/usr", "/bin", "/sbin", "/lib", "/lib64", "/opt", "/var/lib", "/var/log",
}

// within reports whether path is dir or lies in it. Both are clean.
func within(path, dir string) bool {
	if path == dir || dir == "/" {
		return true
	}

	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

// openExtraRoots opens the extra roots. Each must be an absolute path of an
// existing directory. It is refused when it, or what it resolves to, is the
// file system root, overlaps the workspace, a protected path or the home
// directory in either direction, or is boxd's own executable's directory.
// A wrong entry fails the start of the daemon: it is never skipped.
func openExtraRoots(names []string, workspace string) ([]extraRoot, error) {
	protected := append([]string{}, protectedPaths...)

	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		protected = append(protected, filepath.Clean(home))
	}

	if exe, err := os.Executable(); err == nil {
		protected = append(protected, filepath.Dir(exe))
	}

	var out []extraRoot

	fail := func(err error) ([]extraRoot, error) {
		for _, e := range out {
			_ = e.root.Close()
		}

		return nil, err
	}

	for _, name := range names {
		if name == "" {
			continue
		}

		if !filepath.IsAbs(name) || strings.ContainsRune(name, 0) {
			return fail(fmt.Errorf("extra file root %q: not an absolute path", name))
		}

		clean := filepath.Clean(name)

		resolved, err := filepath.EvalSymlinks(clean)
		if err != nil {
			return fail(fmt.Errorf("extra file root %q: %w", name, err))
		}

		paths := []string{clean}
		if resolved != clean {
			paths = append(paths, resolved)
		}

		for _, path := range paths {
			if path == "/" {
				return fail(fmt.Errorf("extra file root %q: the file system root is not allowed", name))
			}

			if within(path, workspace) || within(workspace, path) {
				return fail(fmt.Errorf("extra file root %q: overlaps the workspace", name))
			}

			for _, guard := range protected {
				if within(path, guard) || within(guard, path) {
					return fail(fmt.Errorf("extra file root %q: %s is not allowed", name, guard))
				}
			}
		}

		root, err := os.OpenRoot(resolved)
		if err != nil {
			return fail(fmt.Errorf("extra file root %q: %w", name, err))
		}

		out = append(out, extraRoot{paths: paths, root: root})
	}

	return out, nil
}

// locate maps a caller's path to a root and a path relative to it, for the
// two operations an extra root allows. A path of the workspace, and every
// relative path, is the workspace's (extra false). Otherwise an absolute
// path that lies in an extra root, after cleaning, is that root's; the root
// itself is not a file and is refused. Symbolic links are resolved by
// os.Root, which refuses one that leaves the root.
func (d *Daemon) locate(path string) (root *os.Root, rel string, extra bool, err error) {
	rel, err = d.rel(path)
	if err == nil {
		return d.ws(), rel, false, nil
	}

	if strings.ContainsRune(path, 0) || !filepath.IsAbs(path) {
		return nil, "", false, err
	}

	clean := filepath.Clean(path)

	for _, e := range d.extra {
		for _, base := range e.paths {
			rest, ok := strings.CutPrefix(clean, base+string(filepath.Separator))
			if ok && filepath.IsLocal(rest) {
				return e.root, rest, true, nil
			}
		}
	}

	return nil, "", false, err
}

// abs is the path inside the box of a root-relative path.
func (d *Daemon) abs(rel string) string {
	return filepath.Join(d.rootPath, rel)
}

// workdir resolves the working directory of a process: inside the root, an
// existing directory, not reached through a link that leaves the root.
func (d *Daemon) workdir(path string) (string, error) {
	rel, err := d.rel(path)
	if err != nil {
		return "", err
	}

	st, err := d.ws().Stat(rel)
	if err != nil {
		return "", err
	}

	if !st.IsDir() {
		return "", errors.New("working directory is not a directory")
	}

	return d.abs(rel), nil
}

// escapes reports whether err is os.Root refusing a path that leaves the root.
func escapes(err error) bool {
	return err != nil && (errors.Is(err, errOutside) || strings.Contains(err.Error(), "path escapes from parent"))
}

// connectErr maps a file error to a Connect error.
func connectErr(err error) error {
	switch {
	case err == nil:
		return nil
	case escapes(err):
		return connect.NewError(connect.CodePermissionDenied, errOutside.Error())
	case errors.Is(err, fs.ErrNotExist):
		return connect.NewError(connect.CodeNotFound, "no such file or directory")
	case errors.Is(err, fs.ErrExist):
		return connect.NewError(connect.CodeAlreadyExists, "already exists")
	case errors.Is(err, fs.ErrPermission):
		return connect.NewError(connect.CodePermissionDenied, "permission denied")
	}

	return connect.NewError(connect.CodeInternal, err.Error())
}
