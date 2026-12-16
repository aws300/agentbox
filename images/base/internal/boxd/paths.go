package boxd

import (
	"errors"
	"io/fs"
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

	st, err := d.root.Stat(rel)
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
