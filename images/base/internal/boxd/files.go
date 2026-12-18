package boxd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
)

// uploadSeq makes the names of temporary upload files unique.
var uploadSeq atomic.Uint64

// handleDownload is GET /files?path=...: the content of one file, binary
// safe. The file is in the workspace or in an extra root.
func (d *Daemon) handleDownload(w http.ResponseWriter, r *http.Request) {
	root, rel, _, err := d.locate(r.URL.Query().Get("path"))
	if err != nil || rel == "." {
		fileError(w, http.StatusBadRequest, "invalid path")

		return
	}

	// Without blocking: opening a named pipe would wait for a writer.
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		httpFileError(w, err)

		return
	}

	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		httpFileError(w, err)

		return
	}

	if !st.Mode().IsRegular() {
		fileError(w, http.StatusBadRequest, "not a regular file")

		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	_, _ = io.Copy(w, f)
}

// handleUpload is POST /files: it writes a file, creating its parent
// directories and replacing an existing file. The body is either
// application/octet-stream with the path in the query, or multipart/form-data
// whose "file" parts are written to the query path or, without one, to each
// part's file name.
func (d *Daemon) handleUpload(w http.ResponseWriter, r *http.Request) {
	queryPath := r.URL.Query().Get("path")

	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" {
		entry, status, err := d.writeFile(queryPath, r.Body)
		if err != nil {
			fileError(w, status, err.Error())

			return
		}

		writeJSON(w, http.StatusOK, []uploaded{entry})

		return
	}

	parts, err := r.MultipartReader()
	if err != nil {
		fileError(w, http.StatusBadRequest, "invalid multipart body")

		return
	}

	var out []uploaded

	for {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			fileError(w, http.StatusBadRequest, "invalid multipart body")

			return
		}

		if part.FormName() != "file" {
			continue
		}

		path := queryPath
		if path == "" {
			path = part.FileName()
		}

		entry, status, err := d.writeFile(path, part)
		if err != nil {
			fileError(w, status, err.Error())

			return
		}

		out = append(out, entry)
	}

	if len(out) == 0 {
		fileError(w, http.StatusBadRequest, "no file in the request")

		return
	}

	writeJSON(w, http.StatusOK, out)
}

// uploaded is one element of the upload answer, as in envd.
type uploaded struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// writeFile writes body to path through a temporary file in the same
// directory, so a failed upload never leaves a truncated file.
func (d *Daemon) writeFile(path string, body io.Reader) (uploaded, int, error) {
	rel, err := d.rel(path)
	if err != nil || rel == "." {
		return uploaded{}, http.StatusBadRequest, errors.New("invalid path")
	}

	dir := filepath.Dir(rel)

	err = d.ws().MkdirAll(dir, 0o755)
	if err != nil {
		return uploaded{}, fileStatus(err), publicFileError(err)
	}

	if st, err := d.ws().Stat(rel); err == nil && st.IsDir() {
		return uploaded{}, http.StatusBadRequest, errors.New("path is a directory")
	}

	tmp := filepath.Join(dir, fmt.Sprintf(".boxd-upload-%d-%d", os.Getpid(), uploadSeq.Add(1)))

	f, err := d.ws().OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return uploaded{}, fileStatus(err), publicFileError(err)
	}

	_, err = io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = d.ws().Rename(tmp, rel)
	}

	if err != nil {
		_ = d.ws().Remove(tmp)

		return uploaded{}, fileStatus(err), publicFileError(err)
	}

	abs := d.abs(rel)

	return uploaded{Path: abs, Name: filepath.Base(abs), Type: "file"}, http.StatusOK, nil
}

func fileStatus(err error) int {
	switch {
	case escapes(err):
		return http.StatusBadRequest
	case errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound
	case errors.Is(err, fs.ErrPermission):
		return http.StatusForbidden
	}

	return http.StatusInternalServerError
}

// publicFileError is the message of a file error without the host path.
func publicFileError(err error) error {
	switch {
	case escapes(err):
		return errOutside
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("no such file or directory")
	case errors.Is(err, fs.ErrPermission):
		return errors.New("permission denied")
	}

	return errors.New("file operation failed")
}

func httpFileError(w http.ResponseWriter, err error) {
	fileError(w, fileStatus(err), publicFileError(err).Error())
}

func fileError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"code": status, "message": msg})
}
