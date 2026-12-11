package fastzip

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zip"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pnpmEntry and the functions around it build an archive that approximates
// pnpm's node_modules layout: every package is installed once under
// node_modules/.pnpm/<pkg>@<ver>/node_modules/<pkg>, with a symlink from the
// flat node_modules/<pkg> and from every dependent package's own
// node_modules/<dep> back into the store. This is deep and has many
// symlinks, close to the worst case for a path-resolving extractor, and is
// the shape reported in https://github.com/saracen/fastzip/issues/57's
// extraction slowdown.
type pnpmEntry struct {
	name string
	link string
}

func (e pnpmEntry) mode() os.FileMode {
	switch {
	case e.link != "":
		return os.ModeSymlink | 0o777
	case strings.HasSuffix(e.name, "/"):
		return os.ModeDir | 0o777
	default:
		return 0o644
	}
}

func buildPnpmZip(entries []pnpmEntry) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		fh := &zip.FileHeader{Name: e.name}
		fh.SetMode(e.mode())
		w, err := zw.CreateHeader(fh)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(w, e.link); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func pnpmTreeEntries(packages, filesPerPackage, depsPerPackage int) []pnpmEntry {
	var entries []pnpmEntry

	entries = append(entries, pnpmEntry{name: "node_modules/"}, pnpmEntry{name: "node_modules/.pnpm/"})

	storeDir := func(i int) string {
		return fmt.Sprintf("node_modules/.pnpm/pkg%d@1.0.0/node_modules/", i)
	}
	pkgDir := func(i int) string {
		return storeDir(i) + fmt.Sprintf("pkg%d/", i)
	}

	for i := 0; i < packages; i++ {
		entries = append(entries,
			pnpmEntry{name: storeDir(i)},
			pnpmEntry{name: pkgDir(i)},
		)

		for f := 0; f < filesPerPackage; f++ {
			entries = append(entries, pnpmEntry{name: pkgDir(i) + fmt.Sprintf("file%d.js", f)})
		}

		// Flat top-level symlink, as pnpm creates for every direct
		// dependency. The target is relative to node_modules/, where the
		// link lives.
		entries = append(entries, pnpmEntry{
			name: "node_modules/pkg" + strconv.Itoa(i),
			link: strings.TrimPrefix(strings.TrimSuffix(pkgDir(i), "/"), "node_modules/"),
		})

		// Each package depends on a handful of others, resolved through a
		// symlink in its own nested node_modules, mirroring real pnpm trees.
		if depsPerPackage > 0 {
			entries = append(entries, pnpmEntry{name: storeDir(i) + "node_modules/"})
		}
		for d := 0; d < depsPerPackage; d++ {
			dep := (i + d + 1) % packages
			entries = append(entries, pnpmEntry{
				name: pkgDir(i) + fmt.Sprintf("node_modules/pkg%d", dep),
				link: "../../../../pkg" + strconv.Itoa(dep) + "@1.0.0/node_modules/pkg" + strconv.Itoa(dep),
			})
		}
	}

	return entries
}

// TestExtractPnpmTreeBeyondDirRootCacheSize extracts a pnpm-style tree with
// more directories than dirRootCacheSize, so the extractor's directory-root
// cache (see dirroot.go) is forced to evict entries mid-extraction. Every
// file, directory and dependency symlink must still end up correct: a
// dirRootCache bug (e.g. reusing a Root for the wrong directory, or
// confusing a stale handle for a current one) would show up as files
// landing in the wrong place rather than as an error.
func TestExtractPnpmTreeBeyondDirRootCacheSize(t *testing.T) {
	packages := dirRootCacheSize + 50
	entries := pnpmTreeEntries(packages, 2, 3)

	data, err := buildPnpmZip(entries)
	require.NoError(t, err)

	root := t.TempDir()
	e, err := NewExtractorFromReader(bytes.NewReader(data), int64(len(data)), root)
	require.NoError(t, err)
	defer e.Close()

	require.NoError(t, e.Extract(context.Background()))

	root, err = filepath.EvalSymlinks(root)
	require.NoError(t, err)

	for i := 0; i < packages; i++ {
		for f := 0; f < 2; f++ {
			path := filepath.Join(root, "node_modules", ".pnpm", fmt.Sprintf("pkg%d@1.0.0", i),
				"node_modules", fmt.Sprintf("pkg%d", i), fmt.Sprintf("file%d.js", f))
			assert.FileExists(t, path)
		}

		flat := filepath.Join(root, "node_modules", fmt.Sprintf("pkg%d", i))
		resolved, err := filepath.EvalSymlinks(flat)
		require.NoError(t, err, "flat symlink for pkg%d does not resolve", i)
		assert.FileExists(t, filepath.Join(resolved, "file0.js"))

		for d := 0; d < 3; d++ {
			dep := (i + d + 1) % packages
			depLink := filepath.Join(root, "node_modules", ".pnpm", fmt.Sprintf("pkg%d@1.0.0", i),
				"node_modules", fmt.Sprintf("pkg%d", i), "node_modules", fmt.Sprintf("pkg%d", dep))
			resolved, err := filepath.EvalSymlinks(depLink)
			require.NoError(t, err, "dependency symlink %s does not resolve", depLink)
			assert.Equal(t,
				filepath.Join(root, "node_modules", ".pnpm", fmt.Sprintf("pkg%d@1.0.0", dep), "node_modules", fmt.Sprintf("pkg%d", dep)),
				resolved,
				"dependency symlink %s resolves to the wrong package", depLink,
			)
		}
	}
}

// BenchmarkExtractPnpmTree extracts a pnpm-style tree: many small files,
// deep paths and symlinks.
func BenchmarkExtractPnpmTree(b *testing.B) {
	entries := pnpmTreeEntries(200, 5, 3)
	data, err := buildPnpmZip(entries)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		root := b.TempDir()
		e, err := NewExtractorFromReader(bytes.NewReader(data), int64(len(data)), root)
		if err != nil {
			b.Fatal(err)
		}
		if err := e.Extract(context.Background()); err != nil {
			b.Fatal(err)
		}
		e.Close()
	}
}
