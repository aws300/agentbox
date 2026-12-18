package boxd

import (
	"context"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/aws300/agentbox/images/base/gen/filesystem"
	"github.com/aws300/agentbox/images/base/gen/filesystem/filesystemconnect"
)

// maxListEntries bounds one ListDir answer.
const maxListEntries = 10000

// filesystemService implements the envd filesystem service without the
// watchers, which answer Unimplemented.
type filesystemService struct {
	filesystemconnect.UnimplementedFilesystemHandler

	d *Daemon
}

func (s *filesystemService) Stat(_ context.Context, req *filesystem.StatRequest) (*filesystem.StatResponse, error) {
	rel, err := s.d.rel(req.GetPath())
	if err != nil {
		return nil, connectErr(err)
	}

	entry, err := s.d.entry(rel)
	if err != nil {
		return nil, connectErr(err)
	}

	return &filesystem.StatResponse{Entry: entry}, nil
}

func (s *filesystemService) MakeDir(
	_ context.Context, req *filesystem.MakeDirRequest,
) (*filesystem.MakeDirResponse, error) {
	rel, err := s.d.rel(req.GetPath())
	if err != nil {
		return nil, connectErr(err)
	}

	if _, err = s.d.root.Lstat(rel); err == nil {
		return nil, connectErr(fs.ErrExist)
	}

	err = s.d.root.MkdirAll(rel, 0o755)
	if err != nil {
		return nil, connectErr(err)
	}

	entry, err := s.d.entry(rel)
	if err != nil {
		return nil, connectErr(err)
	}

	return &filesystem.MakeDirResponse{Entry: entry}, nil
}

func (s *filesystemService) Move(_ context.Context, req *filesystem.MoveRequest) (*filesystem.MoveResponse, error) {
	src, err := s.d.rel(req.GetSource())
	if err != nil {
		return nil, connectErr(err)
	}

	dst, err := s.d.rel(req.GetDestination())
	if err != nil {
		return nil, connectErr(err)
	}

	if src == "." || dst == "." {
		return nil, connect.NewError(connect.CodeInvalidArgument, "the workspace root cannot be moved")
	}

	err = s.d.root.MkdirAll(filepath.Dir(dst), 0o755)
	if err != nil {
		return nil, connectErr(err)
	}

	err = s.d.root.Rename(src, dst)
	if err != nil {
		return nil, connectErr(err)
	}

	entry, err := s.d.entry(dst)
	if err != nil {
		return nil, connectErr(err)
	}

	return &filesystem.MoveResponse{Entry: entry}, nil
}

func (s *filesystemService) ListDir(
	_ context.Context, req *filesystem.ListDirRequest,
) (*filesystem.ListDirResponse, error) {
	rel, err := s.d.rel(req.GetPath())
	if err != nil {
		return nil, connectErr(err)
	}

	depth := int(req.GetDepth())
	if depth < 1 {
		depth = 1
	}

	st, err := s.d.root.Stat(rel)
	if err != nil {
		return nil, connectErr(err)
	}

	if !st.IsDir() {
		return nil, connect.NewError(connect.CodeInvalidArgument, "not a directory")
	}

	var entries []*filesystem.EntryInfo

	err = s.d.list(rel, depth, &entries)
	if err != nil {
		return nil, connectErr(err)
	}

	return &filesystem.ListDirResponse{Entries: entries}, nil
}

func (s *filesystemService) Remove(
	_ context.Context, req *filesystem.RemoveRequest,
) (*filesystem.RemoveResponse, error) {
	root, rel, extra, err := s.d.locate(req.GetPath())
	if err != nil {
		return nil, connectErr(err)
	}

	if rel == "." {
		return nil, connect.NewError(connect.CodeInvalidArgument, "the workspace root cannot be removed")
	}

	st, err := root.Lstat(rel)
	if err != nil {
		return nil, connectErr(err)
	}

	if extra {
		// Outside the workspace only a regular file goes, never a directory
		// with what is in it, a link, a socket or a device.
		if !st.Mode().IsRegular() {
			return nil, connect.NewError(connect.CodePermissionDenied, "only a regular file can be removed here")
		}

		err = root.Remove(rel)
	} else {
		err = root.RemoveAll(rel)
	}

	if err != nil {
		return nil, connectErr(err)
	}

	return &filesystem.RemoveResponse{}, nil
}

// list appends the entries of dir, descending depth levels. Symbolic links are
// listed and never followed.
func (d *Daemon) list(dir string, depth int, out *[]*filesystem.EntryInfo) error {
	f, err := d.root.Open(dir)
	if err != nil {
		return err
	}

	names, err := f.Readdirnames(-1)
	_ = f.Close()

	if err != nil {
		return err
	}

	sort.Strings(names)

	for _, name := range names {
		if len(*out) >= maxListEntries {
			return nil
		}

		rel := filepath.Join(dir, name)

		entry, err := d.entry(rel)
		if err != nil {
			continue // removed while listing
		}

		*out = append(*out, entry)

		if depth > 1 && entry.GetType() == filesystem.FileType_FILE_TYPE_DIRECTORY {
			err = d.list(rel, depth-1, out)
			if err != nil {
				continue
			}
		}
	}

	return nil
}

// entry describes a root-relative path. It does not follow a final link.
func (d *Daemon) entry(rel string) (*filesystem.EntryInfo, error) {
	st, err := d.root.Lstat(rel)
	if err != nil {
		return nil, err
	}

	abs := d.abs(rel)
	e := &filesystem.EntryInfo{
		Name:         filepath.Base(abs),
		Path:         abs,
		Size:         st.Size(),
		Mode:         uint32(st.Mode().Perm()),
		Permissions:  st.Mode().String(),
		ModifiedTime: timestamppb.New(st.ModTime()),
	}

	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		e.Owner = strconv.FormatUint(uint64(sys.Uid), 10)
		e.Group = strconv.FormatUint(uint64(sys.Gid), 10)
	}

	switch {
	case st.Mode()&fs.ModeSymlink != 0:
		e.Type = filesystem.FileType_FILE_TYPE_SYMLINK
		e.IsSymlink = true

		if target, err := d.root.Readlink(rel); err == nil {
			e.SymlinkTarget = &target
		}
	case st.IsDir():
		e.Type = filesystem.FileType_FILE_TYPE_DIRECTORY
	default:
		e.Type = filesystem.FileType_FILE_TYPE_FILE
	}

	return e, nil
}
