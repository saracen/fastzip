package fastzip

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zip"
	"github.com/klauspost/compress/zstd"
	"github.com/saracen/fastzip/internal/extrafield"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testExtract(t *testing.T, filename string, files map[string]testFile) map[string]os.FileInfo {
	dir := t.TempDir()
	e, err := NewExtractor(filename, dir)
	require.NoError(t, err)
	defer e.Close()

	for _, f := range e.Files() {
		assert.Equal(t, filepath.ToSlash(f.Name), f.Name, "zip file path separator not /")
	}

	require.NoError(t, e.Extract(context.Background()))

	result := make(map[string]os.FileInfo)
	err = filepath.Walk(dir, func(pathname string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, pathname)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		rel = filepath.ToSlash(rel)
		require.Contains(t, files, rel)

		result[pathname] = fi

		mode := files[rel].mode
		if symlinkMetadataPreserved || fi.Mode()&os.ModeSymlink == 0 {
			assert.Equal(t, mode.Perm(), fi.Mode().Perm(), "file %v perm not equal", rel)
		}
		assert.Equal(t, mode.IsDir(), fi.IsDir(), "file %v is_dir not equal", rel)
		assert.Equal(t, mode&os.ModeSymlink, fi.Mode()&os.ModeSymlink, "file %v mode symlink not equal", rel)

		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}

		contents, err := os.ReadFile(pathname)
		require.NoError(t, err)
		assert.Equal(t, string(files[rel].contents), string(contents))

		return nil
	})
	require.NoError(t, err)

	return result
}

func TestExtractCancelContext(t *testing.T) {
	twoMB := strings.Repeat("1", 2*1024*1024)
	testFiles := map[string]testFile{}
	for i := 0; i < 100; i++ {
		testFiles[fmt.Sprintf("file_%d", i)] = testFile{mode: 0666, contents: twoMB}
	}

	files, dir := testCreateFiles(t, testFiles)
	defer os.RemoveAll(dir)

	testCreateArchive(t, dir, files, func(filename, chroot string) {
		e, err := NewExtractor(filename, dir, WithExtractorConcurrency(1))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer func() { done <- struct{}{} }()

			require.EqualError(t, e.Extract(ctx), "context canceled")
		}()

		// Poll rather than spin, so that Extract gets to run on platforms
		// that can't preempt a busy goroutine, such as js/wasm.
		timeout := time.After(30 * time.Second)
		poll := time.NewTicker(time.Millisecond)
		defer poll.Stop()

		for {
			select {
			case <-done:
				return

			case <-timeout:
				t.Fatal("Extract did not return after cancellation")

			case <-poll.C:
				// cancel as soon as any data is written
				if bytes, _ := e.Written(); bytes > 0 {
					cancel()
				}
			}
		}
	})
}

func TestExtractorWithDecompressor(t *testing.T) {
	testFiles := map[string]testFile{
		"foo.go": {mode: 0666},
		"bar.go": {mode: 0666},
	}

	files, dir := testCreateFiles(t, testFiles)
	defer os.RemoveAll(dir)

	testCreateArchive(t, dir, files, func(filename, chroot string) {
		e, err := NewExtractor(filename, dir)
		require.NoError(t, err)
		e.RegisterDecompressor(zip.Deflate, StdFlateDecompressor())
		defer e.Close()

		require.NoError(t, e.Extract(context.Background()))
	})
}

func TestExtractorWithConcurrency(t *testing.T) {
	testFiles := map[string]testFile{
		"foo.go": {mode: 0666},
		"bar.go": {mode: 0666},
	}

	concurrencyTests := []struct {
		concurrency int
		pass        bool
	}{
		{-1, false},
		{0, false},
		{1, true},
		{30, true},
	}

	files, dir := testCreateFiles(t, testFiles)
	defer os.RemoveAll(dir)

	testCreateArchive(t, dir, files, func(filename, chroot string) {
		for _, test := range concurrencyTests {
			e, err := NewExtractor(filename, dir, WithExtractorConcurrency(test.concurrency))
			if test.pass {
				assert.NoError(t, err)
				require.NoError(t, e.Close())
			} else {
				assert.Error(t, err)
				_, err = NewExtractor(filename, dir, WithSharedExtractorConcurrency(test.concurrency))
				assert.ErrorIs(t, err, ErrMinConcurrency)
			}
		}
	})
}

// Hold each regular file at the start of decompression until release is closed.
func startHeldExtract(ctx context.Context, t *testing.T, archive, dst string, release <-chan struct{}, opts ...ExtractorOption) (<-chan struct{}, <-chan error) {
	t.Helper()
	e, err := NewExtractor(archive, dst, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	started := make(chan struct{}, len(e.Files()))
	e.RegisterDecompressor(zip.Store, func(r io.Reader) io.ReadCloser {
		started <- struct{}{}
		<-release
		return io.NopCloser(r)
	})
	done := make(chan error, 1)
	go func() { done <- e.Extract(ctx) }()
	synctest.Wait()
	return started, done
}

func TestSharedExtractorConcurrency(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "files.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipFile(t, zw, "one", "1")
		testZipFile(t, zw, "two", "2")
	})

	synctest.Test(t, func(t *testing.T) {
		shared := WithSharedExtractorConcurrency(2)
		dstA, dstB := t.TempDir(), t.TempDir()
		releaseA, releaseB := make(chan struct{}), make(chan struct{})
		a, doneA := startHeldExtract(t.Context(), t, archive, dstA, releaseA, shared, WithExtractorConcurrency(1))
		b, doneB := startHeldExtract(t.Context(), t, archive, dstB, releaseB, WithExtractorConcurrency(2), shared)
		assert.Len(t, a, 1)
		assert.Len(t, b, 1)

		// An extractor outside the group can still make progress.
		assert.NoError(t, testExtractArchive(t, archive, t.TempDir()))
		assert.NoError(t, testExtractArchive(t, archive, t.TempDir(), WithSharedExtractorConcurrency(2)))

		// B can take both slots before A has finished its second file.
		close(releaseA)
		synctest.Wait()
		assert.Len(t, b, 2)

		close(releaseB)
		assert.NoError(t, <-doneA)
		assert.NoError(t, <-doneB)
		for _, dst := range []string{dstA, dstB} {
			for name, want := range map[string]string{"one": "1", "two": "2"} {
				got, err := os.ReadFile(filepath.Join(dst, name))
				require.NoError(t, err)
				assert.Equal(t, want, string(got))
			}
		}
	})
}

func TestSharedExtractorCancellation(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "file.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipFile(t, zw, "file", "contents")
	})

	synctest.Test(t, func(t *testing.T) {
		shared := WithSharedExtractorConcurrency(1)
		release := make(chan struct{})
		owner, done := startHeldExtract(t.Context(), t, archive, t.TempDir(), release, shared)
		assert.Len(t, owner, 1)
		ctx, cancel := context.WithCancel(t.Context())
		waiting, result := startHeldExtract(ctx, t, archive, t.TempDir(), release, shared)
		assert.Empty(t, result)
		cancel()
		synctest.Wait()
		assert.Len(t, result, 1)
		assert.Empty(t, waiting)
		close(release)
		assert.ErrorIs(t, <-result, context.Canceled)
		assert.NoError(t, <-done)
	})
}

func TestSharedExtractorError(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "file.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipFile(t, zw, "file", "contents")
	})

	synctest.Test(t, func(t *testing.T) {
		shared := WithSharedExtractorConcurrency(1)
		e, err := NewExtractor(archive, t.TempDir(), shared)
		require.NoError(t, err)
		defer e.Close()
		e.RegisterDecompressor(zip.Store, func(io.Reader) io.ReadCloser {
			return io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
		})
		require.ErrorIs(t, e.Extract(t.Context()), io.ErrUnexpectedEOF)
		require.NoError(t, testExtractArchive(t, archive, t.TempDir(), shared))
	})
}

func TestNewExtractorClosesOwnedReader(t *testing.T) {
	testCreateArchive(t, t.TempDir(), nil, func(filename, chroot string) {
		for _, concurrency := range []int{-1, 0, 1} {
			t.Run(fmt.Sprint(concurrency), func(t *testing.T) {
				f, err := os.Open(filename)
				require.NoError(t, err)
				defer f.Close()
				fi, err := f.Stat()
				require.NoError(t, err)
				zr, err := zip.NewReader(f, fi.Size())
				require.NoError(t, err)

				e, err := newExtractor(zr, f, chroot, []ExtractorOption{WithExtractorConcurrency(concurrency)})
				if concurrency <= 0 {
					require.Nil(t, e)
					require.ErrorIs(t, err, ErrMinConcurrency)
				} else {
					require.NoError(t, err)
					_, err = f.Stat()
					require.NoError(t, err)
					require.NoError(t, e.Close())
				}

				_, err = f.Read(make([]byte, 1))
				require.ErrorIs(t, err, os.ErrClosed)
			})
		}
	})
}

type extractorErrorCloser struct {
	closed bool
	err    error
}

func (c *extractorErrorCloser) Close() error {
	c.closed = true
	return c.err
}

func TestNewExtractorPreservesOptionError(t *testing.T) {
	optionErr := errors.New("invalid extractor option")
	c := &extractorErrorCloser{err: errors.New("close failed")}
	e, err := newExtractor(nil, c, t.TempDir(), []ExtractorOption{
		func(*extractorOptions) error { return optionErr },
	})
	require.Nil(t, e)
	require.ErrorIs(t, err, optionErr)
	require.True(t, c.closed)
}

func TestNewExtractorFromReaderKeepsCallerFileOpen(t *testing.T) {
	testCreateArchive(t, t.TempDir(), nil, func(filename, chroot string) {
		for _, concurrency := range []int{-1, 0, 1} {
			t.Run(fmt.Sprint(concurrency), func(t *testing.T) {
				f, err := os.Open(filename)
				require.NoError(t, err)
				defer f.Close()
				fi, err := f.Stat()
				require.NoError(t, err)

				e, err := NewExtractorFromReader(f, fi.Size(), chroot, WithExtractorConcurrency(concurrency))
				if concurrency <= 0 {
					require.Nil(t, e)
					require.ErrorIs(t, err, ErrMinConcurrency)
				} else {
					require.NoError(t, err)
					require.NoError(t, e.Close())
				}

				_, err = f.Stat()
				require.NoError(t, err)
			})
		}
	})
}

func TestExtractorWithChownErrorHandler(t *testing.T) {
	testFiles := map[string]testFile{
		"foo.go": {mode: 0666},
		"bar.go": {mode: 0666},
	}

	files, dir := testCreateFiles(t, testFiles)
	defer os.RemoveAll(dir)

	testCreateArchive(t, dir, files, func(filename, chroot string) {
		e, err := NewExtractor(filename, dir, WithExtractorChownErrorHandler(func(name string, err error) error {
			assert.Fail(t, "should have no error")
			return nil
		}))
		assert.NoError(t, err)
		assert.NoError(t, e.Extract(context.Background()))
		require.NoError(t, e.Close())
	})
}

func TestExtractorFromReader(t *testing.T) {
	testFiles := map[string]testFile{
		"foo.go": {mode: 0666},
		"bar.go": {mode: 0666},
	}

	files, dir := testCreateFiles(t, testFiles)
	defer os.RemoveAll(dir)

	testCreateArchive(t, dir, files, func(filename, chroot string) {
		f, err := os.Open(filename)
		require.NoError(t, err)

		fi, err := f.Stat()
		require.NoError(t, err)

		e, err := NewExtractorFromReader(f, fi.Size(), chroot)
		require.NoError(t, err)
		require.NoError(t, e.Extract(context.Background()))
		require.NoError(t, e.Close())
	})
}

func TestExtractorDetectSymlinkTraversal(t *testing.T) {
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "vuln.zip")
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	zw := zip.NewWriter(f)

	// create symlink
	symlink := &zip.FileHeader{Name: "root/inner"}
	symlink.SetMode(os.ModeSymlink)
	w, err := zw.CreateHeader(symlink)
	require.NoError(t, err)

	_, err = w.Write([]byte("../"))
	require.NoError(t, err)

	// create file within symlink
	_, err = zw.Create("root/inner/vuln")
	require.NoError(t, err)

	zw.Close()
	f.Close()

	e, err := NewExtractor(archivePath, dir)
	require.NoError(t, err)
	defer e.Close()

	require.Error(t, e.Extract(context.Background()))
}

func aopts(options ...ArchiverOption) []ArchiverOption {
	return options
}

func benchmarkExtractOptions(b *testing.B, stdDeflate bool, ao []ArchiverOption, eo ...ExtractorOption) {
	files := make(map[string]os.FileInfo)
	filepath.Walk(*archiveDir, func(filename string, fi os.FileInfo, err error) error {
		files[filename] = fi
		return nil
	})

	dir := b.TempDir()
	archiveName := filepath.Join(dir, "fastzip-benchmark-extract.zip")
	f, err := os.Create(archiveName)
	require.NoError(b, err)
	defer os.Remove(f.Name())

	ao = append(ao, WithStageDirectory(dir))
	a, err := NewArchiver(f, *archiveDir, ao...)
	require.NoError(b, err)

	err = a.Archive(context.Background(), files)
	require.NoError(b, err)
	require.NoError(b, a.Close())
	require.NoError(b, f.Close())
	b.ReportAllocs()
	b.ResetTimer()

	fi, _ := os.Stat(archiveName)
	b.SetBytes(fi.Size())
	for n := 0; n < b.N; n++ {
		e, err := NewExtractor(archiveName, dir, eo...)
		if stdDeflate {
			e.RegisterDecompressor(zip.Deflate, StdFlateDecompressor())
		}
		require.NoError(b, err)
		require.NoError(b, e.Extract(context.Background()))
	}
}

func TestExtractSymlinkDirectoryTimestamps(t *testing.T) {
	// Create a specific past time for testing (different from fixedModTime used by testCreateFiles)
	pastTime := time.Date(2019, 3, 15, 14, 30, 0, 0, time.UTC)

	testFiles := map[string]testFile{
		"target_file":          {mode: 0644, contents: "target content"},
		"parent_dir":           {mode: 0755 | os.ModeDir},
		"parent_dir/symlink":   {mode: 0777 | os.ModeSymlink, contents: "../target_file"},
		"another_dir":          {mode: 0755 | os.ModeDir},
		"another_dir/file.txt": {mode: 0644, contents: "regular file"},
	}

	// Create files using the existing test helper
	files, dir := testCreateFiles(t, testFiles)
	defer os.RemoveAll(dir)

	// Override timestamps on directories to our specific past time
	// (testCreateFiles sets all timestamps to fixedModTime = 2020-02-01)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "parent_dir"), pastTime, pastTime))
	require.NoError(t, os.Chtimes(filepath.Join(dir, "another_dir"), pastTime, pastTime))

	// Update the FileInfo in the map to reflect the new timestamps
	parentDirPath := filepath.Join(dir, "parent_dir")
	anotherDirPath := filepath.Join(dir, "another_dir")

	parentDirInfo, err := os.Lstat(parentDirPath)
	require.NoError(t, err)
	anotherDirInfo, err := os.Lstat(anotherDirPath)
	require.NoError(t, err)

	// Update the FileInfo entries using the exact absolute paths
	files[parentDirPath] = parentDirInfo
	files[anotherDirPath] = anotherDirInfo

	testCreateArchive(t, dir, files, func(filename, chroot string) {
		// Extract to a new directory
		extractDir := t.TempDir()
		e, err := NewExtractor(filename, extractDir)
		require.NoError(t, err)
		defer e.Close()

		// Wait a bit to ensure current time is different from pastTime
		time.Sleep(50 * time.Millisecond)
		currentTime := time.Now()

		require.NoError(t, e.Extract(context.Background()))

		// Check that directory containing symlink preserved its timestamp
		parentDirPath := filepath.Join(extractDir, "parent_dir")
		parentDirInfo, err := os.Lstat(parentDirPath)
		require.NoError(t, err)

		// The directory timestamp should match the original archived time,
		// not the current extraction time
		actualTime := parentDirInfo.ModTime().UTC().Truncate(time.Second)
		expectedTime := pastTime.Truncate(time.Second)
		extractTime := currentTime.UTC().Truncate(time.Second)

		assert.Equal(t, expectedTime, actualTime,
			"Directory containing symlink should preserve original timestamp (%v), not extraction time (%v)",
			expectedTime, extractTime)

		// Also check that regular directory (without symlink) preserves timestamp
		anotherDirPath := filepath.Join(extractDir, "another_dir")
		anotherDirInfo, err := os.Lstat(anotherDirPath)
		require.NoError(t, err)

		actualTime2 := anotherDirInfo.ModTime().UTC().Truncate(time.Second)
		assert.Equal(t, expectedTime, actualTime2,
			"Regular directory should also preserve original timestamp")

		// Verify symlink itself exists and points to correct target
		symlinkPath := filepath.Join(extractDir, "parent_dir", "symlink")
		symlinkInfo, err := os.Lstat(symlinkPath)
		require.NoError(t, err)

		// Verify it's actually a symlink
		assert.True(t, symlinkInfo.Mode()&os.ModeSymlink != 0,
			"Should be a symlink")

		// Verify symlink points to correct target
		target, err := os.Readlink(symlinkPath)
		require.NoError(t, err)

		// Test that the symlink actually resolves to the expected file
		expectedTargetPath := filepath.Join(extractDir, "target_file")
		actualTargetPath := filepath.Join(filepath.Dir(symlinkPath), target)
		actualTargetPath = filepath.Clean(actualTargetPath)

		// Verify both paths point to the same file
		expectedInfo, err := os.Stat(expectedTargetPath)
		require.NoError(t, err)
		actualInfo, err := os.Stat(actualTargetPath)
		require.NoError(t, err)

		// Compare file contents or other properties to ensure they're the same file
		assert.Equal(t, expectedInfo.Size(), actualInfo.Size(),
			"Symlink should resolve to the correct target file")

		// The key assertion: ensure directories containing symlinks
		// don't have their timestamps updated during symlink creation
		timeDifference := actualTime.Sub(extractTime).Abs()
		assert.Greater(t, timeDifference, time.Duration(30*time.Second),
			"Directory timestamp should be significantly different from extraction time, "+
				"indicating it was preserved from the archive rather than updated during extraction")
	})
}

func BenchmarkExtractStore_1(b *testing.B) {
	benchmarkExtractOptions(b, true, aopts(WithArchiverMethod(zip.Store)), WithExtractorConcurrency(1))
}

func BenchmarkExtractStore_2(b *testing.B) {
	benchmarkExtractOptions(b, true, aopts(WithArchiverMethod(zip.Store)), WithExtractorConcurrency(2))
}

func BenchmarkExtractStore_4(b *testing.B) {
	benchmarkExtractOptions(b, true, aopts(WithArchiverMethod(zip.Store)), WithExtractorConcurrency(4))
}

func BenchmarkExtractStore_8(b *testing.B) {
	benchmarkExtractOptions(b, true, aopts(WithArchiverMethod(zip.Store)), WithExtractorConcurrency(8))
}

func BenchmarkExtractStore_16(b *testing.B) {
	benchmarkExtractOptions(b, true, aopts(WithArchiverMethod(zip.Store)), WithExtractorConcurrency(16))
}

func BenchmarkExtractStandardFlate_1(b *testing.B) {
	benchmarkExtractOptions(b, true, nil, WithExtractorConcurrency(1))
}

func BenchmarkExtractStandardFlate_2(b *testing.B) {
	benchmarkExtractOptions(b, true, nil, WithExtractorConcurrency(2))
}

func BenchmarkExtractStandardFlate_4(b *testing.B) {
	benchmarkExtractOptions(b, true, nil, WithExtractorConcurrency(4))
}

func BenchmarkExtractStandardFlate_8(b *testing.B) {
	benchmarkExtractOptions(b, true, nil, WithExtractorConcurrency(8))
}

func BenchmarkExtractStandardFlate_16(b *testing.B) {
	benchmarkExtractOptions(b, true, nil, WithExtractorConcurrency(16))
}

func BenchmarkExtractNonStandardFlate_1(b *testing.B) {
	benchmarkExtractOptions(b, false, nil, WithExtractorConcurrency(1))
}

func BenchmarkExtractNonStandardFlate_2(b *testing.B) {
	benchmarkExtractOptions(b, false, nil, WithExtractorConcurrency(2))
}

func BenchmarkExtractNonStandardFlate_4(b *testing.B) {
	benchmarkExtractOptions(b, false, nil, WithExtractorConcurrency(4))
}

func BenchmarkExtractNonStandardFlate_8(b *testing.B) {
	benchmarkExtractOptions(b, false, nil, WithExtractorConcurrency(8))
}

func BenchmarkExtractNonStandardFlate_16(b *testing.B) {
	benchmarkExtractOptions(b, false, nil, WithExtractorConcurrency(16))
}

func BenchmarkExtractZstd_1(b *testing.B) {
	benchmarkExtractOptions(b, false, aopts(WithArchiverMethod(zstd.ZipMethodWinZip)), WithExtractorConcurrency(1))
}

func BenchmarkExtractZstd_2(b *testing.B) {
	benchmarkExtractOptions(b, false, aopts(WithArchiverMethod(zstd.ZipMethodWinZip)), WithExtractorConcurrency(2))
}

func BenchmarkExtractZstd_4(b *testing.B) {
	benchmarkExtractOptions(b, false, aopts(WithArchiverMethod(zstd.ZipMethodWinZip)), WithExtractorConcurrency(4))
}

func BenchmarkExtractZstd_8(b *testing.B) {
	benchmarkExtractOptions(b, false, aopts(WithArchiverMethod(zstd.ZipMethodWinZip)), WithExtractorConcurrency(8))
}

func BenchmarkExtractZstd_16(b *testing.B) {
	benchmarkExtractOptions(b, false, aopts(WithArchiverMethod(zstd.ZipMethodWinZip)), WithExtractorConcurrency(16))
}

// testWriteZip writes a zip archive to filename, calling fn to add entries.
func testWriteZip(t *testing.T, filename string, fn func(zw *zip.Writer)) {
	t.Helper()

	f, err := os.Create(filename)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	fn(zw)
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
}

func testZipEntry(t *testing.T, zw *zip.Writer, name string, mode os.FileMode, contents string) {
	t.Helper()

	hdr := &zip.FileHeader{Name: name, Modified: fixedModTime}
	hdr.SetMode(mode)
	w, err := zw.CreateHeader(hdr)
	require.NoError(t, err)
	_, err = w.Write([]byte(contents))
	require.NoError(t, err)
}

func testZipFile(t *testing.T, zw *zip.Writer, name, contents string) {
	t.Helper()
	testZipEntry(t, zw, name, 0644, contents)
}

func testZipDir(t *testing.T, zw *zip.Writer, name string) {
	t.Helper()
	testZipEntry(t, zw, name+"/", os.ModeDir|0755, "")
}

func testZipSymlink(t *testing.T, zw *zip.Writer, name, target string) {
	t.Helper()
	testZipEntry(t, zw, name, os.ModeSymlink|0777, target)
}

func testExtractArchive(t *testing.T, filename, chroot string, opts ...ExtractorOption) error {
	t.Helper()

	e, err := NewExtractor(filename, chroot, opts...)
	require.NoError(t, err)
	defer e.Close()

	return e.Extract(context.Background())
}

// testChroot returns a chroot and a sibling "outside" directory that nothing
// should ever be written to.
func testChroot(t *testing.T) (chroot, outside string) {
	t.Helper()

	base := t.TempDir()
	chroot = filepath.Join(base, "chroot")
	outside = filepath.Join(base, "outside")
	require.NoError(t, os.Mkdir(chroot, 0755))
	require.NoError(t, os.Mkdir(outside, 0755))

	return chroot, outside
}

func TestExtractorCreatesChroot(t *testing.T) {
	chroot := filepath.Join(t.TempDir(), "new", "nested")
	archive := filepath.Join(t.TempDir(), "archive.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipFile(t, zw, "file", "contents")
	})

	require.NoError(t, testExtractArchive(t, archive, chroot))
	assert.FileExists(t, filepath.Join(chroot, "file"))
}

func TestExtractorRejectsEntryOutsideChroot(t *testing.T) {
	chroot, outside := testChroot(t)
	archive := filepath.Join(t.TempDir(), "archive.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipFile(t, zw, "../outside/escaped.txt", "outside extraction root")
	})

	require.Error(t, testExtractArchive(t, archive, chroot))
	assert.NoFileExists(t, filepath.Join(outside, "escaped.txt"))
}

// A symbolic link that already exists under the chroot, however it got there,
// must not redirect an entry's write outside of the chroot (GHSA-8gwq-33fg-g56p).
func TestExtractorDoesNotWriteThroughExistingSymlink(t *testing.T) {
	tests := []struct {
		name   string
		link   string // path of the pre-existing link, relative to the chroot
		target func(outside string) string
	}{
		{"absolute", "pivot", func(outside string) string { return outside }},
		{"relative", "pivot", func(string) string { return filepath.Join("..", "outside") }},
		{"nested", "real/pivot", func(string) string { return filepath.Join("..", "..", "outside") }},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chroot, outside := testChroot(t)
			link := filepath.Join(chroot, filepath.FromSlash(tc.link))
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0755))
			require.NoError(t, os.Symlink(tc.target(outside), link))

			archive := filepath.Join(t.TempDir(), "archive.zip")
			testWriteZip(t, archive, func(zw *zip.Writer) {
				testZipFile(t, zw, tc.link+"/escaped.txt", "outside extraction root")
			})

			err := testExtractArchive(t, archive, chroot)
			require.ErrorIs(t, err, ErrSymlinkEscapesChroot)
			assert.Contains(t, err.Error(), link, "error should name the link")
			assert.NoFileExists(t, filepath.Join(outside, "escaped.txt"))

			// the link itself is left alone: it was not the entry being extracted
			fi, err := os.Lstat(link)
			require.NoError(t, err)
			assert.NotZero(t, fi.Mode()&os.ModeSymlink)
		})
	}
}

// A directory entry extracted where a regular file exists replaces the file,
// rather than leaving the file in place with the directory's metadata applied.
func TestExtractorReplacesFileWithDirectory(t *testing.T) {
	chroot, _ := testChroot(t)
	require.NoError(t, os.WriteFile(filepath.Join(chroot, "d"), []byte("file"), 0600))

	archive := filepath.Join(t.TempDir(), "archive.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipDir(t, zw, "d")
		testZipFile(t, zw, "d/inner.txt", "inner")
	})

	require.NoError(t, testExtractArchive(t, archive, chroot))

	fi, err := os.Lstat(filepath.Join(chroot, "d"))
	require.NoError(t, err)
	assert.True(t, fi.IsDir())
	assert.FileExists(t, filepath.Join(chroot, "d", "inner.txt"))
}

// A symbolic link's own modification time is set on the link, not its target.
func TestExtractorPreservesSymlinkTimes(t *testing.T) {
	if !symlinkMetadataPreserved {
		t.Skip("symlink times are only set on unix")
	}

	chroot, _ := testChroot(t)
	archive := filepath.Join(t.TempDir(), "archive.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipFile(t, zw, "target", "contents")
		testZipSymlink(t, zw, "dir/link", "../target")
	})

	require.NoError(t, testExtractArchive(t, archive, chroot))

	fi, err := os.Lstat(filepath.Join(chroot, "dir", "link"))
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink)
	assert.Equal(t, fixedModTime.Unix(), fi.ModTime().Unix())
}

// A symbolic link created by extracting one archive must not redirect the
// writes of a later archive extracted into the same chroot (GHSA-7m8w-fxx8-hp3f).
func TestExtractorDoesNotWriteThroughSymlinkFromEarlierArchive(t *testing.T) {
	chroot, outside := testChroot(t)
	dir := t.TempDir()

	first := filepath.Join(dir, "first.zip")
	testWriteZip(t, first, func(zw *zip.Writer) {
		testZipSymlink(t, zw, "link", "../outside")
	})

	second := filepath.Join(dir, "second.zip")
	testWriteZip(t, second, func(zw *zip.Writer) {
		testZipFile(t, zw, "link/pwned.txt", "owned")
	})

	// the default policy preserves the link as stored
	require.NoError(t, testExtractArchive(t, first, chroot))
	target, err := os.Readlink(filepath.Join(chroot, "link"))
	require.NoError(t, err)
	assert.Equal(t, "../outside", filepath.ToSlash(target))

	require.ErrorIs(t, testExtractArchive(t, second, chroot), ErrSymlinkEscapesChroot)
	assert.NoFileExists(t, filepath.Join(outside, "pwned.txt"))
}

// An entry extracted where a symbolic link already exists replaces the link,
// rather than being written to, or changing the metadata of, the link's target.
func TestExtractorReplacesSymlinkInTheWay(t *testing.T) {
	chroot, outside := testChroot(t)
	require.NoError(t, os.WriteFile(filepath.Join(outside, "target.txt"), []byte("original"), 0644))
	require.NoError(t, os.Mkdir(filepath.Join(outside, "dir"), 0755))
	require.NoError(t, os.Symlink(filepath.Join("..", "outside", "target.txt"), filepath.Join(chroot, "file")))
	require.NoError(t, os.Symlink(filepath.Join("..", "outside", "dir"), filepath.Join(chroot, "dir")))

	archive := filepath.Join(t.TempDir(), "archive.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipFile(t, zw, "file", "replaced")
		testZipDir(t, zw, "dir")
		testZipFile(t, zw, "dir/inner.txt", "inner")
	})

	require.NoError(t, testExtractArchive(t, archive, chroot))

	fi, err := os.Lstat(filepath.Join(chroot, "file"))
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular(), "symlink should have been replaced by the file")
	contents, err := os.ReadFile(filepath.Join(chroot, "file"))
	require.NoError(t, err)
	assert.Equal(t, "replaced", string(contents))

	fi, err = os.Lstat(filepath.Join(chroot, "dir"))
	require.NoError(t, err)
	assert.True(t, fi.IsDir() && fi.Mode()&os.ModeSymlink == 0, "symlink should have been replaced by the directory")
	assert.FileExists(t, filepath.Join(chroot, "dir", "inner.txt"))

	contents, err = os.ReadFile(filepath.Join(outside, "target.txt"))
	require.NoError(t, err)
	assert.Equal(t, "original", string(contents))
	assert.NoFileExists(t, filepath.Join(outside, "dir", "inner.txt"))
}

func TestExtractorSymlinkPolicy(t *testing.T) {
	type link struct{ name, target string }

	tests := []struct {
		name    string
		onDisk  []link // links created under the chroot before extraction
		files   []string
		links   []link // archive symlink entries, in archive order
		escapes bool
	}{
		{
			name:  "relative within chroot",
			files: []string{"file"},
			links: []link{{"sub/link", "../file"}},
		},
		{
			name:  "dangling within chroot",
			links: []link{{"link", "missing"}},
		},
		{
			name:    "absolute",
			links:   []link{{"link", "ABSOLUTE"}},
			escapes: true,
		},
		{
			name:    "relative outside",
			links:   []link{{"link", "../../x"}},
			escapes: true,
		},
		{
			name:    "relative outside from subdirectory",
			links:   []link{{"a/b/link", "../../../x"}},
			escapes: true,
		},
		{
			// hop is created before it is resolved, so this exercises the
			// resolution through root rather than a check of the target string
			name:    "chain leaving chroot",
			links:   []link{{"chain", "hop"}, {"hop", "../outside"}},
			escapes: true,
		},
		{
			name:    "through link already on disk",
			onDisk:  []link{{"pre", "../outside"}},
			links:   []link{{"link", "pre"}},
			escapes: true,
		},
		{
			// lexically a/../../c leaves the chroot, but a is a link to x/y so
			// the link physically resolves to c inside it
			name:   "relative through directory link inside chroot",
			onDisk: []link{{"a", "x/y"}},
			files:  []string{"c", "x/y/.keep"},
			links:  []link{{"a/link", "../../c"}},
		},
	}

	for _, tc := range tests {
		for _, contain := range []bool{false, true} {
			name := tc.name + "/preserve"
			if contain {
				name = tc.name + "/contain"
			}

			t.Run(name, func(t *testing.T) {
				chroot, _ := testChroot(t)
				for _, f := range tc.files {
					require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(chroot, filepath.FromSlash(f))), 0755))
				}
				for _, l := range tc.onDisk {
					require.NoError(t, os.Symlink(filepath.FromSlash(l.target), filepath.Join(chroot, l.name)))
				}

				archive := filepath.Join(t.TempDir(), "archive.zip")
				testWriteZip(t, archive, func(zw *zip.Writer) {
					for _, f := range tc.files {
						testZipFile(t, zw, f, "contents")
					}
					for _, l := range tc.links {
						target := l.target
						if target == "ABSOLUTE" {
							// absolute, even though it points inside the chroot
							target = filepath.Join(chroot, "file")
						}
						testZipSymlink(t, zw, l.name, target)
					}
				})

				var opts []ExtractorOption
				if contain {
					opts = append(opts, WithExtractorSymlinkPolicy(SymlinkPolicyContain))
				}

				err := testExtractArchive(t, archive, chroot, opts...)
				if !contain || !tc.escapes {
					require.NoError(t, err)
					for _, l := range tc.links {
						_, err := os.Lstat(filepath.Join(chroot, l.name))
						assert.NoError(t, err, "link %s should have been created", l.name)
					}
					return
				}

				require.ErrorIs(t, err, ErrSymlinkEscapesChroot)

				// the rejected link is not left behind
				last := tc.links[len(tc.links)-1]
				_, err = os.Lstat(filepath.Join(chroot, last.name))
				assert.ErrorIs(t, err, os.ErrNotExist, "rejected link %s should not exist", last.name)
			})
		}
	}
}

// Setuid, setgid and sticky bits stored in the archive are not applied, as
// they never were: only permission bits are set on extracted entries.
func TestExtractorDropsSetuidSetgidStickyBits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permission bits")
	}

	chroot, _ := testChroot(t)
	archive := filepath.Join(t.TempDir(), "archive.zip")
	testWriteZip(t, archive, func(zw *zip.Writer) {
		testZipEntry(t, zw, "setuid", os.ModeSetuid|0755, "")
		testZipEntry(t, zw, "setgid", os.ModeSetgid|0755, "")
		testZipEntry(t, zw, "sticky/", os.ModeDir|os.ModeSticky|0755, "")
	})

	require.NoError(t, testExtractArchive(t, archive, chroot))

	for _, name := range []string{"setuid", "setgid", "sticky"} {
		fi, err := os.Lstat(filepath.Join(chroot, name))
		require.NoError(t, err)
		assert.Zero(t, fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky), "%s should have no special bits", name)
		assert.Equal(t, os.FileMode(0755), fi.Mode().Perm(), "%s perm", name)
	}
}

// A malformed Info-ZIP New Unix field is reported as an error.
func TestExtractorRejectsMalformedUnixField(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        os.FileMode
		concurrency int
	}{
		{"file", 0644, 1},
		{"file", 0644, 4},
		{"dir/", os.ModeDir | 0755, 1},
	} {
		t.Run(fmt.Sprintf("%s concurrency %d", tc.name, tc.concurrency), func(t *testing.T) {
			chroot, _ := testChroot(t)
			archive := filepath.Join(t.TempDir(), "archive.zip")
			testWriteZip(t, archive, func(zw *zip.Writer) {
				hdr := &zip.FileHeader{Name: tc.name, Modified: fixedModTime}
				hdr.SetMode(tc.mode)
				// version 1, UID size 4, UID 1000, then nothing.
				hdr.Extra = []byte{0x75, 0x78, 6, 0, 1, 4, 0xe8, 3, 0, 0}
				_, err := zw.CreateHeader(hdr)
				require.NoError(t, err)
			})

			err := testExtractArchive(t, archive, chroot, WithExtractorConcurrency(tc.concurrency))
			require.ErrorIs(t, err, extrafield.ErrInvalidFormat)
		})
	}
}
