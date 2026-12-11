package fastzip

import (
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

	r, err := c.acquire("a/b")
	require.NoError(t, err)
	defer c.release("a/b")

	f, err := r.OpenFile("file.txt", os.O_CREATE|os.O_WRONLY, 0644)
	require.NoError(t, err)
	f.Close()

	assert.FileExists(t, filepath.Join(chroot, "a", "b", "file.txt"))
}

func TestDirRootCacheReusesEntryForSameDir(t *testing.T) {
	c, _ := newTestDirRootCache(t, "a")

	r1, err := c.acquire("a")
	require.NoError(t, err)
	c.release("a")

	r2, err := c.acquire("a")
	require.NoError(t, err)
	c.release("a")

	assert.Same(t, r1, r2, "acquire should return the same cached *os.Root for the same directory")
}

func TestDirRootCacheDifferentDirsGetDifferentRoots(t *testing.T) {
	c, _ := newTestDirRootCache(t, "a", "b")

	ra, err := c.acquire("a")
	require.NoError(t, err)
	defer c.release("a")

	rb, err := c.acquire("b")
	require.NoError(t, err)
	defer c.release("b")

	assert.NotSame(t, ra, rb)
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
	heldRoot, err := c.acquire(dirs[0])
	require.NoError(t, err)

	for _, d := range dirs[1:] {
		_, err := c.acquire(d)
		require.NoError(t, err)
		c.release(d)
	}

	// heldRoot must still be usable: it was never released, so eviction
	// must not have closed it despite the cache holding far more entries
	// than dirRootCacheSize by this point.
	f, err := heldRoot.OpenFile("still-open.txt", os.O_CREATE|os.O_WRONLY, 0644)
	require.NoError(t, err, "cached Root for an in-use directory was closed during eviction")
	f.Close()

	c.release(dirs[0])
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
		_, err := c.acquire(d)
		require.NoError(t, err)
		c.release(d)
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
			r, err := c.acquire(dir)
			if !assert.NoError(t, err) {
				return
			}
			defer c.release(dir)

			f, err := r.OpenFile(strconv.Itoa(i), os.O_CREATE|os.O_WRONLY, 0644)
			if assert.NoError(t, err) {
				f.Close()
			}
		}(dir, i)
	}
	wg.Wait()
}
