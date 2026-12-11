package fastzip

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestDirRootCache(t *testing.T, dirs ...string) (*dirRootCache, string) {
	chroot := t.TempDir()
	for _, d := range dirs {
		require.NoError(t, os.MkdirAll(filepath.Join(chroot, d), 0777))
	}

	root, err := os.OpenRoot(chroot)
	require.NoError(t, err)
	t.Cleanup(func() { root.Close() })

	c := newDirRootCache(root)
	t.Cleanup(c.close)

	return c, chroot
}

func TestDirRootCacheAcquireReturnsWorkingRoot(t *testing.T) {
	c, chroot := newTestDirRootCache(t, "a/b")

	d, err := c.acquire("a/b")
	require.NoError(t, err)
	defer c.release(d)

	f, err := d.root.OpenFile("file.txt", os.O_CREATE|os.O_WRONLY, 0644)
	require.NoError(t, err)
	f.Close()

	assert.FileExists(t, filepath.Join(chroot, "a", "b", "file.txt"))
}

func TestDirRootCacheReusesEntryForSameDir(t *testing.T) {
	c, _ := newTestDirRootCache(t, "a")

	d1, err := c.acquire("a")
	require.NoError(t, err)
	c.release(d1)

	d2, err := c.acquire("a")
	require.NoError(t, err)
	c.release(d2)

	assert.Same(t, d1.root, d2.root, "acquire should return the same cached *os.Root for the same directory")
}

func TestDirRootCacheDifferentDirsGetDifferentRoots(t *testing.T) {
	c, _ := newTestDirRootCache(t, "a", "b")

	da, err := c.acquire("a")
	require.NoError(t, err)
	defer c.release(da)

	db, err := c.acquire("b")
	require.NoError(t, err)
	defer c.release(db)

	assert.NotSame(t, da.root, db.root)
}

func TestDirRootCacheAcquireErrorsForMissingDir(t *testing.T) {
	c, _ := newTestDirRootCache(t)

	_, err := c.acquire("does-not-exist")
	assert.Error(t, err)
}

// TestDirRootCacheDoesNotCloseInUseEntryDuringEviction checks that an
// entry with an outstanding acquire survives eviction, even when the
// cache is well over its size limit: eviction must skip entries that are
// still in use rather than closing a Root a concurrent caller still holds.
func TestDirRootCacheDoesNotCloseInUseEntryDuringEviction(t *testing.T) {
	dirs := make([]string, dirRootCacheSize+10)
	for i := range dirs {
		dirs[i] = filepath.Join("d", strconv.Itoa(i))
	}
	c, _ := newTestDirRootCache(t, dirs...)

	// Hold dirs[0] open across the eviction caused by acquiring every
	// other directory.
	held, err := c.acquire(dirs[0])
	require.NoError(t, err)

	for _, d := range dirs[1:] {
		e, err := c.acquire(d)
		require.NoError(t, err)
		c.release(e)
	}

	// held's Root must still be usable: it was never released, so eviction
	// must not have closed it despite the cache holding far more entries
	// than dirRootCacheSize by this point.
	f, err := held.root.OpenFile("still-open.txt", os.O_CREATE|os.O_WRONLY, 0644)
	require.NoError(t, err, "cached Root for an in-use directory was closed during eviction")
	f.Close()

	c.release(held)
}

// TestDirRootCacheEvictsDownToSizeLimit checks that once entries are
// released, the cache is trimmed back down towards dirRootCacheSize.
func TestDirRootCacheEvictsDownToSizeLimit(t *testing.T) {
	dirs := make([]string, dirRootCacheSize+20)
	for i := range dirs {
		dirs[i] = filepath.Join("d", strconv.Itoa(i))
	}
	c, _ := newTestDirRootCache(t, dirs...)

	for _, d := range dirs {
		e, err := c.acquire(d)
		require.NoError(t, err)
		c.release(e)
	}

	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()

	assert.LessOrEqual(t, n, dirRootCacheSize)
}

// TestDirRootCacheConcurrentAcquireRelease exercises acquire/release from
// many goroutines against a small set of shared directories, which is the
// pattern the extractor's per-file goroutines use.
func TestDirRootCacheConcurrentAcquireRelease(t *testing.T) {
	c, _ := newTestDirRootCache(t, "a", "b", "c")

	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		dir := []string{"a", "b", "c"}[i%3]
		go func(dir string, i int) {
			defer wg.Done()
			d, err := c.acquire(dir)
			if !assert.NoError(t, err) {
				return
			}
			defer c.release(d)

			f, err := d.root.OpenFile(strconv.Itoa(i), os.O_CREATE|os.O_WRONLY, 0644)
			if assert.NoError(t, err) {
				f.Close()
			}
		}(dir, i)
	}
	wg.Wait()
}

// TestDirRootCacheInvalidate checks that invalidating a directory drops its
// Root and those of the directories beneath it, but not its siblings', and
// that an entry in use at the time stays usable until it is released.
func TestDirRootCacheInvalidate(t *testing.T) {
	sub := filepath.Join("a", "b")
	c, _ := newTestDirRootCache(t, sub, "ab")

	held, err := c.acquire(sub)
	require.NoError(t, err)
	for _, dir := range []string{"a", "ab"} {
		d, err := c.acquire(dir)
		require.NoError(t, err)
		c.release(d)
	}

	c.invalidate("a")

	c.mu.Lock()
	_, hasA := c.entries["a"]
	_, hasSub := c.entries[sub]
	_, hasSibling := c.entries["ab"]
	order := append([]string(nil), c.order...)
	c.mu.Unlock()
	assert.False(t, hasA)
	assert.False(t, hasSub)
	assert.True(t, hasSibling, "a sibling whose name starts with the directory's must be kept")
	assert.Equal(t, []string{"ab"}, order)

	f, err := held.root.OpenFile("still-open.txt", os.O_CREATE|os.O_WRONLY, 0644)
	require.NoError(t, err, "an entry in use was closed when it was invalidated")
	f.Close()
	c.release(held)

	_, err = held.root.Stat(".")
	assert.Error(t, err, "an invalidated entry should be closed once it is released")

	again, err := c.acquire(sub)
	require.NoError(t, err)
	defer c.release(again)
	assert.NotSame(t, held.root, again.root)
}

// TestExtractDirectoryEntryReplacesExistingSymlink checks that when a
// directory entry replaces a symbolic link left by an earlier extraction,
// the files after it are extracted into the new directory, not through a
// Root cached for the directory the link led to.
func TestExtractDirectoryEntryReplacesExistingSymlink(t *testing.T) {
	chroot := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(chroot, "real", "sub"), 0777))
	if err := os.Symlink("real", filepath.Join(chroot, "d")); err != nil {
		t.Skip("symlinks are not available:", err)
	}

	var entries []pnpmEntry
	for i := 0; i < 20; i++ {
		entries = append(entries, pnpmEntry{name: fmt.Sprintf("d/x%d", i)}, pnpmEntry{name: fmt.Sprintf("d/sub/x%d", i)})
	}
	entries = append(entries,
		// An unrelated file, so that with one worker every file above has
		// been written, through the link, before the directory entry.
		pnpmEntry{name: "z"},
		pnpmEntry{name: "d/"},
		pnpmEntry{name: "d/y"},
		pnpmEntry{name: "d/sub/y"},
	)
	data, err := buildPnpmZip(entries)
	require.NoError(t, err)

	e, err := NewExtractorFromReader(bytes.NewReader(data), int64(len(data)), chroot, WithExtractorConcurrency(1))
	require.NoError(t, err)
	require.NoError(t, e.Extract(context.Background()))

	fi, err := os.Lstat(filepath.Join(chroot, "d"))
	require.NoError(t, err)
	require.True(t, fi.IsDir(), "d should be a directory, not a symbolic link")
	assert.FileExists(t, filepath.Join(chroot, "d", "y"))
	assert.FileExists(t, filepath.Join(chroot, "d", "sub", "y"))
	assert.NoFileExists(t, filepath.Join(chroot, "real", "y"))
	assert.NoFileExists(t, filepath.Join(chroot, "real", "sub", "y"))
}

// TestExtractSymlinkEntryReplacesDirectoryEntry checks that an archive with a
// directory entry and then a symbolic link entry of the same name, whose
// target is outside of the link's directory but inside the chroot, still
// extracts: the directory entry's metadata is set through the link.
func TestExtractSymlinkEntryReplacesDirectoryEntry(t *testing.T) {
	chroot := t.TempDir()
	data, err := buildPnpmZip([]pnpmEntry{
		{name: "a/"},
		{name: "a/b/"},
		{name: "c/"},
		{name: "a/b", link: "../c"},
	})
	require.NoError(t, err)

	e, err := NewExtractorFromReader(bytes.NewReader(data), int64(len(data)), chroot)
	require.NoError(t, err)
	require.NoError(t, e.Extract(context.Background()))

	target, err := os.Readlink(filepath.Join(chroot, "a", "b"))
	require.NoError(t, err)
	assert.Equal(t, filepath.FromSlash("../c"), target)
}
