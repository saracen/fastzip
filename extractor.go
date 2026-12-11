package fastzip

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/zip"
	"github.com/klauspost/compress/zstd"
	"github.com/saracen/fastzip/internal/extrafield"
	"golang.org/x/sync/errgroup"
)

var bufioWriterPool = sync.Pool{
	New: func() interface{} {
		return bufio.NewWriterSize(nil, 32*1024)
	},
}

var (
	defaultDecompressor     = FlateDecompressor()
	defaultZstdDecompressor = ZstdDecompressor()
)

// ErrSymlinkEscapesChroot is returned, wrapped with the offending entry, when
// an entry cannot be extracted because a symbolic link already on disk in its
// path is absolute or leads outside of the chroot, or, when extracting with
// SymlinkPolicyContain, when a symbolic link entry's target is absolute or
// resolves outside of the chroot.
var ErrSymlinkEscapesChroot = errors.New("symlink target is absolute or resolves outside of chroot")

// Extractor is an opinionated Zip file extractor.
//
// Files are extracted in parallel. Only regular files, symlinks and directories
// are supported. Files can only be extracted to the specified chroot directory.
//
// Every filesystem operation is performed relative to the chroot through an
// os.Root, so an entry is never created, written or has its metadata changed
// outside of the chroot, even when a symbolic link that leads outside of it
// already exists in the extraction directory from a previous extraction. A
// symbolic link or file found where an entry is to be extracted is replaced by
// the entry rather than written through. As os.Root never follows an absolute
// symbolic link, an entry whose path passes through one already on disk fails
// even if the link points inside the chroot.
//
// Symbolic link entries are created as stored in the archive by default, so
// the extracted tree may contain links that point outside of the chroot. See
// WithExtractorSymlinkPolicy to reject such links.
//
// Access permissions, ownership (unix) and modification times are preserved.
type Extractor struct {
	// This 2 fields are accessed via atomic operations
	// They are at the start of the struct so they are properly 8 byte aligned
	written, entries int64

	zr      *zip.Reader
	closer  io.Closer
	m       sync.Mutex
	options extractorOptions
	chroot  string
}

// NewExtractor opens a zip file and returns a new extractor.
//
// Close() should be called to close the extractor's underlying zip.Reader
// when done.
func NewExtractor(filename, chroot string, opts ...ExtractorOption) (*Extractor, error) {
	zr, err := zip.OpenReader(filename)
	if err != nil {
		return nil, err
	}

	return newExtractor(&zr.Reader, zr, chroot, opts)
}

// NewExtractor returns a new extractor, reading from the reader provided.
//
// The size of the archive should be provided.
//
// Unlike with NewExtractor(), calling Close() on the extractor is unnecessary.
func NewExtractorFromReader(r io.ReaderAt, size int64, chroot string, opts ...ExtractorOption) (*Extractor, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, err
	}

	return newExtractor(zr, nil, chroot, opts)
}

func newExtractor(r *zip.Reader, c io.Closer, chroot string, opts []ExtractorOption) (_ *Extractor, err error) {
	defer func() {
		if err != nil && c != nil {
			c.Close()
		}
	}()

	if chroot, err = filepath.Abs(chroot); err != nil {
		return nil, err
	}

	e := &Extractor{
		chroot: chroot,
		zr:     r,
		closer: c,
	}

	e.options.concurrency = runtime.GOMAXPROCS(0)
	for _, o := range opts {
		err := o(&e.options)
		if err != nil {
			return nil, err
		}
	}

	e.RegisterDecompressor(zip.Deflate, defaultDecompressor)
	e.RegisterDecompressor(zstd.ZipMethodWinZip, defaultZstdDecompressor)

	return e, nil
}

// RegisterDecompressor allows custom decompressors for a specified method ID.
// The common methods Store and Deflate are built in.
func (e *Extractor) RegisterDecompressor(method uint16, dcomp zip.Decompressor) {
	e.zr.RegisterDecompressor(method, dcomp)
}

// Files returns the file within the archive.
func (e *Extractor) Files() []*zip.File {
	return e.zr.File
}

// Close closes the underlying ZipReader.
func (e *Extractor) Close() error {
	if e.closer == nil {
		return nil
	}
	return e.closer.Close()
}

// Written returns how many bytes and entries have been written to disk.
// Written can be called whilst extraction is in progress.
func (e *Extractor) Written() (bytes, entries int64) {
	return atomic.LoadInt64(&e.written), atomic.LoadInt64(&e.entries)
}

// Extract extracts files, creates symlinks and directories from the
// archive. The chroot directory is created if it does not exist.
func (e *Extractor) Extract(ctx context.Context) (err error) {
	if err := os.MkdirAll(e.chroot, 0777); err != nil {
		return err
	}

	// Every operation below goes through root, which resolves each path
	// component relative to the chroot and fails if a symbolic link leads
	// outside of it. Checking the entry name alone cannot provide this: the
	// link may already be on disk from a previous extraction.
	root, err := os.OpenRoot(e.chroot)
	if err != nil {
		return err
	}
	defer dclose(root, &err)

	// dirRoots caches a Root for every directory that has had a regular
	// file extracted into it, so createFile and updateFileMetadata can
	// operate on it by base name instead of re-resolving the full path
	// from the chroot for every file. It's only used for operations that
	// target a file by base name within a directory already known to be
	// inside the chroot; symlink targets and directory entries still go
	// through the chroot-scoped root below, since they can themselves
	// reference a different part of the chroot.
	dirRoots := newDirRootCache(root)
	defer dirRoots.close()

	// createdDirs records directories already created (or confirmed to
	// exist) during this call, so that the MkdirAll below, which walks
	// every path component through root from the chroot, isn't repeated
	// for every entry sharing a parent that was just created. Only this
	// loop and the symlink loop below read createdDirs, and they run
	// sequentially. When a directory entry replaces what was at its path,
	// the paths recorded at and beneath it are forgotten, along with their
	// cached Roots: they were reached through what was replaced.
	createdDirs := make(map[string]struct{})

	// linkedDirs records the directories in createdDirs that a symbolic
	// link entry then replaced. A directory entry for such a path has its
	// metadata set through the link, which a Root scoped to the link's
	// directory can't follow if it leads out of that directory.
	var linkedDirs map[string]struct{}

	limiter := make(chan struct{}, e.options.concurrency)

	wg, ctx := errgroup.WithContext(ctx)
	defer func() {
		if werr := wg.Wait(); werr != nil {
			err = werr
		}
	}()

	for i, file := range e.zr.File {
		if file.Mode()&irregularModes != 0 {
			continue
		}

		var name string
		name, err = e.entryName(file)
		if err != nil {
			return err
		}

		dir := filepath.Dir(name)
		if _, ok := createdDirs[dir]; !ok {
			if err := root.MkdirAll(dir, 0777); err != nil {
				return e.explainEscape(root, name, err)
			}
			createdDirs[dir] = struct{}{}
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		switch {
		case file.Mode()&os.ModeSymlink != 0:
			// defer the creation of symlinks
			// this is to prevent a traversal vulnerability where a symlink is
			// first created and then files are additional extracted into it
			continue

		case file.Mode().IsDir():
			var replaced bool
			replaced, err = e.createDirectory(root, name, file)
			if replaced {
				// Files extracted to this path before now went through
				// what was replaced, a symbolic link most likely; those
				// after it belong in the new directory.
				dirRoots.invalidate(name)
				prefix := name + string(filepath.Separator)
				for d := range createdDirs {
					if strings.HasPrefix(d, prefix) {
						delete(createdDirs, d)
					}
				}
			}
			if err == nil {
				createdDirs[name] = struct{}{}
			}

		default:
			limiter <- struct{}{}

			gf := e.zr.File[i]
			base := filepath.Base(name)
			wg.Go(func() error {
				defer func() { <-limiter }()

				d, derr := dirRoots.acquire(dir)
				if derr != nil {
					return e.explainEscape(root, name, derr)
				}
				defer dirRoots.release(d)

				err := e.createFile(ctx, d.root, base, gf)
				if err == nil {
					err = e.updateFileMetadata(d.root, base, gf)
				}
				if err != nil {
					return e.explainEscape(root, name, err)
				}
				return nil
			})
		}
		if err != nil {
			return e.explainEscape(root, name, err)
		}
	}

	if err := wg.Wait(); err != nil {
		return err
	}

	// Create all symlinks. This will update parent directory mtimes to current time.
	for _, file := range e.zr.File {
		if file.Mode()&os.ModeSymlink == 0 {
			continue
		}

		name, err := e.entryName(file)
		if err != nil {
			return err
		}

		d, derr := dirRoots.acquire(filepath.Dir(name))
		if derr != nil {
			return e.explainEscape(root, name, derr)
		}

		// createSymlink() handles the symlink's own timestamp preservation
		// but will update the parent directory's mtime to current time.
		err = e.createSymlink(root, d.root, filepath.Base(name), name, file)
		dirRoots.release(d)
		if err != nil {
			return e.explainEscape(root, name, err)
		}

		// The link has replaced an empty directory that this call created or
		// used: a Root cached for it refers to the directory that is gone.
		if _, ok := createdDirs[name]; ok {
			dirRoots.invalidate(name)
			delete(createdDirs, name)
			if linkedDirs == nil {
				linkedDirs = make(map[string]struct{})
			}
			linkedDirs[name] = struct{}{}
		}
	}

	// Update ALL directory metadata after symlinks are created.
	// This ensures all directory timestamps and permissions are correctly preserved.
	for _, file := range e.zr.File {
		if !file.Mode().IsDir() {
			continue
		}

		name, err := e.entryName(file)
		if err != nil {
			return err
		}

		if _, ok := linkedDirs[name]; ok {
			// A symbolic link is at this path now, and the metadata is set
			// on what it leads to, which can be anywhere in the chroot.
			if err := e.updateFileMetadata(root, name, file); err != nil {
				return e.explainEscape(root, name, err)
			}
			continue
		}

		d, derr := dirRoots.acquire(filepath.Dir(name))
		if derr != nil {
			return e.explainEscape(root, name, derr)
		}

		err = e.updateFileMetadata(d.root, filepath.Base(name), file)
		dirRoots.release(d)
		if err != nil {
			return e.explainEscape(root, name, err)
		}
	}

	return nil
}

// entryName returns the path of an archive entry relative to the chroot.
// Entries whose name lexically escapes the chroot are rejected here to give a
// clear error; the os.Root used for every filesystem operation enforces
// containment regardless.
func (e *Extractor) entryName(file *zip.File) (string, error) {
	path, err := filepath.Abs(filepath.Join(e.chroot, file.Name))
	if err != nil {
		return "", err
	}

	if !strings.HasPrefix(path, e.chroot+string(filepath.Separator)) && path != e.chroot {
		return "", fmt.Errorf("%s cannot be extracted outside of chroot (%s)", path, e.chroot)
	}

	return filepath.Rel(e.chroot, path)
}

// createDirectory creates the directory entry name. It reports whether it
// replaced something other than a directory that was in its way.
func (e *Extractor) createDirectory(root *os.Root, name string, file *zip.File) (replaced bool, err error) {
	err = root.Mkdir(name, 0777)
	if err != nil {
		// Anything other than a directory in the way is replaced rather than
		// kept: a symbolic link would otherwise be followed by the entries
		// below it, and a file would have the directory's metadata applied.
		// This is not limited to fs.ErrExist: where os.Root has no openat, as
		// on js and Plan 9, a symbolic link in the way that leads outside of
		// the chroot is reported as escaping it instead.
		if fi, lerr := root.Lstat(name); lerr == nil {
			err = nil
			if !fi.IsDir() {
				if err = root.Remove(name); err == nil {
					replaced = true
					err = root.Mkdir(name, 0777)
				}
			}
		}
	}
	incOnSuccess(&e.entries, err)
	return replaced, err
}

// createSymlink creates the symlink entry file as base in dirRoot, which is
// scoped to the directory containing it. chrootRoot, scoped to the whole
// chroot, is only used to resolve the link's target under
// SymlinkPolicyContain, since the target can reference any other part of
// the chroot; name is base's full path relative to the chroot, used only
// for error messages.
func (e *Extractor) createSymlink(chrootRoot, dirRoot *os.Root, base, name string, file *zip.File) error {
	r, err := file.Open()
	if err != nil {
		return err
	}
	defer r.Close()

	target, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	contain := e.options.symlinkPolicy == SymlinkPolicyContain
	if contain && symlinkTargetIsAbsolute(string(target)) {
		return e.symlinkEscapesError(name, string(target))
	}

	if err := dirRoot.Remove(base); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	if err := dirRoot.Symlink(string(target), base); err != nil {
		return err
	}

	if contain {
		// Resolving the link through chrootRoot follows the whole chain,
		// including links that already existed on disk, and fails if it
		// leaves the chroot. A dangling link that stays inside the chroot
		// is allowed.
		if _, err := chrootRoot.Stat(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			_ = dirRoot.Remove(base)
			if isSymlinkLoop(err) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("%s -> %s: cannot resolve symlink target: %w", filepath.Join(e.chroot, name), target, err)
			}
			return e.symlinkEscapesError(name, string(target))
		}
	}

	err = e.updateFileMetadata(dirRoot, base, file)
	incOnSuccess(&e.entries, err)

	return err
}

func (e *Extractor) symlinkEscapesError(name, target string) error {
	return fmt.Errorf("%s -> %s: %w (%s)", filepath.Join(e.chroot, name), target, ErrSymlinkEscapesChroot, e.chroot)
}

// explainEscape returns a clearer error if an operation on name failed because
// a symbolic link already on disk in its path leads outside of the chroot, as
// os.Root reports this as the bare syscall failure. Otherwise err is returned
// unchanged.
func (e *Extractor) explainEscape(root *os.Root, name string, err error) error {
	prefix := ""
	for _, part := range strings.Split(filepath.Dir(name), string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)

		fi, lerr := root.Lstat(prefix)
		if lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}

		if _, serr := root.Stat(prefix); serr != nil && !errors.Is(serr, fs.ErrNotExist) {
			return fmt.Errorf("%s: %s: %w (%s)", filepath.Join(e.chroot, name), filepath.Join(e.chroot, prefix), ErrSymlinkEscapesChroot, e.chroot)
		}
	}

	return err
}

// symlinkTargetIsAbsolute reports whether a symbolic link target is absolute,
// including Windows drive-relative and rooted forms. Relative targets are not
// checked lexically: whether they leave the chroot depends on the links
// already on disk, so they are checked by resolving the created link through
// root instead.
func symlinkTargetIsAbsolute(target string) bool {
	target = filepath.FromSlash(target)
	return filepath.IsAbs(target) || filepath.VolumeName(target) != "" || strings.HasPrefix(target, string(filepath.Separator))
}

func (e *Extractor) createFile(ctx context.Context, root *os.Root, name string, file *zip.File) (err error) {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	r, err := file.Open()
	if err != nil {
		return err
	}
	defer dclose(r, &err)

	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0666)
	if err != nil {
		return err
	}
	defer dclose(f, &err)

	bw := bufioWriterPool.Get().(*bufio.Writer)
	defer bufioWriterPool.Put(bw)

	bw.Reset(countWriter{f, &e.written, ctx})
	if _, err = bw.ReadFrom(r); err != nil {
		return err
	}

	err = bw.Flush()
	incOnSuccess(&e.entries, err)

	return err
}

func (e *Extractor) updateFileMetadata(root *os.Root, name string, file *zip.File) error {
	unixField, ok, err := extrafield.Lookup(file.Extra, extrafield.UnixNID)
	if err != nil {
		return err
	}

	if err := lchtimes(root, name, file.Mode(), time.Now(), file.Modified); err != nil {
		return err
	}

	if err := lchmod(root, name, file.Mode()); err != nil {
		return err
	}

	if !ok {
		return nil
	}

	uid, gid, err := extrafield.ParseUnixN(unixField)
	if err != nil {
		return err
	}

	err = lchown(root, name, int(uid), int(gid))
	if err == nil {
		return nil
	}

	if e.options.chownErrorHandler == nil {
		return nil
	}

	e.m.Lock()
	defer e.m.Unlock()

	return e.options.chownErrorHandler(file.Name, err)
}
