package fastzip

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// dirRootCacheSize bounds the number of directory-scoped os.Root handles
// kept open at once (each holds one file descriptor or handle). The cache
// can briefly hold more than this many entries if more than
// dirRootCacheSize directories have an operation in flight at once, which
// is itself bounded by the extractor's configured concurrency.
const dirRootCacheSize = 256

// dirRootEntry is a directory's Root, as acquire returns it.
type dirRootEntry struct {
	root *os.Root
	refs int
	// stale is set once the entry has been invalidated: it is no longer in
	// the cache, and is closed when its last user releases it.
	stale bool
}

// dirRootCache caches os.Root handles opened on directories beneath a
// chroot-scoped os.Root, keyed by the directory's path relative to the
// chroot. Every filesystem operation on an os.Root re-resolves the path
// from the root it was opened on; reusing a directory-scoped Root for
// repeated operations on files in that directory (by base name) turns an
// O(depth) resolution into an O(1) one for everything after the first.
//
// The Root of an entry returned by acquire must only be used for operations that target
// the directory it was opened on by base name: it enforces containment
// relative to that directory, not relative to the original chroot, so
// resolving a path that itself needs to cross into a different part of the
// chroot (as a symlink target can) must go through the chroot-scoped Root
// instead.
//
// dirRootCache is safe for concurrent use. Entries are reference counted:
// an entry is only closed once acquired as many times as it has been
// released, so a directory with operations in flight is never closed out
// from under them.
//
// A cached Root refers to the directory that was at its path when it was
// opened. When what is at a path is replaced, invalidate must be called so
// that the path is opened again.
type dirRootCache struct {
	root *os.Root

	mu      sync.Mutex
	entries map[string]*dirRootEntry
	order   []string
}

func newDirRootCache(root *os.Root) *dirRootCache {
	return &dirRootCache{
		root:    root,
		entries: make(map[string]*dirRootEntry),
	}
}

// acquire returns an entry whose Root is scoped to dir, opening and caching
// one through the chroot-scoped Root if there isn't one cached already. dir
// must already exist: acquire does not create it. Every successful call must
// be matched by a call to release, with the entry returned, once its Root is
// no longer being used.
func (c *dirRootCache) acquire(dir string) (*dirRootEntry, error) {
	c.mu.Lock()
	if e, ok := c.entries[dir]; ok {
		e.refs++
		c.mu.Unlock()
		return e, nil
	}
	c.mu.Unlock()

	r, err := c.root.OpenRoot(dir)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Another goroutine may have opened and cached the same directory while
	// this one was blocked on OpenRoot above. Use whichever is already
	// cached and close the now-redundant one: nothing has used it yet.
	if e, ok := c.entries[dir]; ok {
		r.Close()
		e.refs++
		return e, nil
	}

	e := &dirRootEntry{root: r, refs: 1}
	c.entries[dir] = e
	c.order = append(c.order, dir)
	c.evictLocked()

	return e, nil
}

// release matches a prior successful call to acquire that returned e.
func (c *dirRootCache) release(e *dirRootEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e.refs--
	if e.stale {
		if e.refs == 0 {
			e.root.Close()
		}
		return
	}
	c.evictLocked()
}

// invalidate drops the cached Roots of dir and of every directory beneath
// it. It must be called when what is at dir is replaced, by a directory in
// place of a symbolic link or the other way around: the Roots cached for
// those paths refer to the directories that were there before. An entry
// that is still in use is closed once it is released.
func (c *dirRootCache) invalidate(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	prefix := dir + string(filepath.Separator)
	kept := c.order[:0]
	for _, d := range c.order {
		if d != dir && !strings.HasPrefix(d, prefix) {
			kept = append(kept, d)
			continue
		}
		e := c.entries[d]
		delete(c.entries, d)
		e.stale = true
		if e.refs == 0 {
			e.root.Close()
		}
	}
	c.order = kept
}

// evictLocked closes and removes cached entries with no outstanding
// acquire, oldest first, until the cache is back at or under
// dirRootCacheSize. It must be called with mu held.
func (c *dirRootCache) evictLocked() {
	excess := len(c.order) - dirRootCacheSize
	if excess <= 0 {
		return
	}

	kept := c.order[:0]
	evicted := 0
	for _, dir := range c.order {
		e, ok := c.entries[dir]
		if ok && e.refs == 0 && evicted < excess {
			delete(c.entries, dir)
			e.root.Close()
			evicted++
			continue
		}
		kept = append(kept, dir)
	}
	c.order = kept
}

// close closes every Root still cached, regardless of outstanding
// acquires. It must only be called once every goroutine using the cache
// has finished.
func (c *dirRootCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, e := range c.entries {
		e.root.Close()
	}
	c.entries = nil
	c.order = nil
}
