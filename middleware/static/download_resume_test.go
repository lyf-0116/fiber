package static

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/etag"
)

// downloadResumePayload builds the deterministic payload the scenarios serve;
// the pattern keeps every resume segment distinguishable from the file's start.
func downloadResumePayload(n int) []byte {
	content := make([]byte, n)
	for i := range content {
		content[i] = byte(i*31 + i>>5)
	}
	return content
}

// downloadFixture is one temporary package the download scenarios serve.
type downloadFixture struct {
	root    string
	name    string
	target  string
	content []byte
}

// newDownloadFixture writes a deterministic payload of n bytes; the pattern
// keeps every resume segment distinguishable from the file's start.
func newDownloadFixture(t *testing.T, n int) downloadFixture {
	t.Helper()
	root := t.TempDir()
	content := downloadResumePayload(n)
	require.NoError(t, os.WriteFile(filepath.Join(root, "firmware.bin"), content, 0o644))
	return downloadFixture{root: root, name: "firmware.bin", target: "/dl/firmware.bin", content: content}
}

// downloadResumeApp wires the etag middleware in front of a ByteRange static
// route, the chain that produces the whole response's checksum.
func downloadResumeApp(root string) *fiber.App {
	app := fiber.New()
	app.Use(etag.New())
	app.Get("/dl/*", New(root, Config{ByteRange: true, CacheDuration: -1}))
	return app
}

// Test_Static_Download_ETagResumeRoundTrip drives one download session the way a
// resuming downloader does: the whole response carries the strong checksum, and
// the reconnect asks for a suffix with that tag in If-Range. Every offset in the
// table must come back 206 with exactly the requested bytes and the same tag; a
// wrong tag downgrades to the whole file, and a matching tag on an unsatisfiable
// range keeps the 416 with the file's length.
func Test_Static_Download_ETagResumeRoundTrip(t *testing.T) {
	t.Parallel()
	fx := newDownloadFixture(t, 256*1024)
	app := downloadResumeApp(fx.root)

	full := apptest.Expect(t, app, fx.target, fiber.StatusOK)
	require.True(t, bytes.Equal(apptest.BodyBytes(t, full), fx.content))
	checksum := full.Header.Get(fiber.HeaderETag)
	require.Equal(t, string(etag.Generate(fx.content)), checksum, "the whole response keeps the etag checksum")
	require.Equal(t, strconv.Itoa(len(fx.content)), full.Header.Get(fiber.HeaderContentLength))
	require.Equal(t, "bytes", full.Header.Get(fiber.HeaderAcceptRanges))

	for _, offset := range []int{0, 1, 7, 100000, len(fx.content) - 1, len(fx.content) - 7} {
		t.Run(fmt.Sprintf("offset-%d", offset), func(t *testing.T) {
			t.Parallel()
			req := apptest.Req(fiber.MethodGet, fx.target,
				apptest.WithHeader(fiber.HeaderRange, fmt.Sprintf("bytes=%d-", offset)),
				apptest.WithHeader(fiber.HeaderIfRange, checksum))
			resp := apptest.Expect(t, app, req, fiber.StatusPartialContent)
			body := apptest.BodyBytes(t, resp)
			wantLen := len(fx.content) - offset
			require.Equal(t, fmt.Sprintf("bytes %d-%d/%d", offset, len(fx.content)-1, len(fx.content)),
				resp.Header.Get(fiber.HeaderContentRange))
			require.Equal(t, strconv.Itoa(wantLen), resp.Header.Get(fiber.HeaderContentLength))
			require.Len(t, body, wantLen)
			require.True(t, bytes.Equal(body, fx.content[offset:]), "segment bytes at offset %d", offset)
			require.Equal(t, checksum, resp.Header.Get(fiber.HeaderETag), "the segment carries the same validator")
		})
	}

	// A validator the file no longer matches means the representation changed: the
	// whole current file is the answer, with its current checksum.
	stale := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, fx.target,
		apptest.WithHeader(fiber.HeaderRange, "bytes=100000-"),
		apptest.WithHeader(fiber.HeaderIfRange, `"deadbeef"`)), fiber.StatusOK)
	require.Equal(t, fx.content, apptest.BodyBytes(t, stale))
	require.Empty(t, stale.Header.Get(fiber.HeaderContentRange))
	require.Equal(t, strconv.Itoa(len(fx.content)), stale.Header.Get(fiber.HeaderContentLength))
	require.Equal(t, checksum, stale.Header.Get(fiber.HeaderETag))

	// A matching If-Range on a range past the end is a 416 that states the length.
	badRange := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, fx.target,
		apptest.WithHeader(fiber.HeaderRange, fmt.Sprintf("bytes=%d-", len(fx.content)+100)),
		apptest.WithHeader(fiber.HeaderIfRange, checksum)), fiber.StatusRequestedRangeNotSatisfiable)
	require.Equal(t, fmt.Sprintf("bytes */%d", len(fx.content)), badRange.Header.Get(fiber.HeaderContentRange))
	require.Equal(t, "Range Not Satisfiable", apptest.Body(t, badRange))

	// A stale If-Range on an unsatisfiable range serves the whole file instead.
	staleBad := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, fx.target,
		apptest.WithHeader(fiber.HeaderRange, fmt.Sprintf("bytes=%d-", len(fx.content)+100)),
		apptest.WithHeader(fiber.HeaderIfRange, `"deadbeef"`)), fiber.StatusOK)
	require.Equal(t, fx.content, apptest.BodyBytes(t, staleBad))
}

// Test_Static_Download_ConcurrentResumes fires many resumes of one package at
// once with distinct offsets; every one must be answered from the file, never
// downgraded to the whole download. It is run under -race as well.
func Test_Static_Download_ConcurrentResumes(t *testing.T) {
	t.Parallel()
	const goroutines = 32
	const size = 512 * 1024
	fx := newDownloadFixture(t, size)
	app := downloadResumeApp(fx.root)

	warm := apptest.Expect(t, app, fx.target, fiber.StatusOK)
	checksum := warm.Header.Get(fiber.HeaderETag)
	apptest.BodyBytes(t, warm)

	responses := make([]*http.Response, goroutines)
	errs := make([]error, goroutines)
	var wg sync.WaitGroup
	stride := size / goroutines
	testCfg := fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}
	for i := range goroutines {
		offset := i * stride
		wg.Go(func() {
			req := httptest.NewRequest(fiber.MethodGet, fx.target, http.NoBody)
			req.Header.Set(fiber.HeaderRange, fmt.Sprintf("bytes=%d-", offset))
			req.Header.Set(fiber.HeaderIfRange, checksum)
			responses[i], errs[i] = app.Test(req, testCfg)
		})
	}
	wg.Wait()

	for i := range goroutines {
		offset := i * stride
		require.NoError(t, errs[i], "resume %d", i)
		resp := responses[i]
		require.Equal(t, fiber.StatusPartialContent, resp.StatusCode, "resume %d offset %d", i, offset)
		require.Equal(t, fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size), resp.Header.Get(fiber.HeaderContentRange))
		body := apptest.BodyBytes(t, resp)
		require.True(t, bytes.Equal(body, fx.content[offset:]), "resume %d bytes", i)
		require.Equal(t, checksum, resp.Header.Get(fiber.HeaderETag))
	}
}

// Test_Static_Download_CacheForwardsRanges covers the cache layer around the
// download route: the whole representation is cached and still served to plain
// GETs, while a Range resume bypasses the cache (X-Cache unreachable) and gets
// its 206 from static. Both middleware orders are covered, since the etag
// middleware may wrap or be wrapped by the cache.
func Test_Static_Download_CacheForwardsRanges(t *testing.T) {
	t.Parallel()
	fx := newDownloadFixture(t, 128*1024)

	for _, order := range []string{"cache-etag", "etag-cache"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			cacheMW := cache.New(cache.Config{Expiration: time.Minute})
			etagMW := etag.New()
			if order == "cache-etag" {
				app.Use(cacheMW)
				app.Use(etagMW)
			} else {
				app.Use(etagMW)
				app.Use(cacheMW)
			}
			app.Get("/dl/*", New(fx.root, Config{ByteRange: true, CacheDuration: -1}))

			first := cacheDownloadExpect(t, app, fx.target, "miss", fiber.StatusOK)
			checksum := first.Header.Get(fiber.HeaderETag)
			require.Equal(t, string(etag.Generate(fx.content)), checksum)
			apptest.BodyBytes(t, first)

			second := cacheDownloadExpect(t, app, fx.target, "hit", fiber.StatusOK)
			require.True(t, bytes.Equal(apptest.BodyBytes(t, second), fx.content))

			req := apptest.Req(fiber.MethodGet, fx.target,
				apptest.WithHeader(fiber.HeaderRange, "bytes=100000-"),
				apptest.WithHeader(fiber.HeaderIfRange, checksum))
			resume := cacheDownloadExpect(t, app, req, "unreachable", fiber.StatusPartialContent)
			require.Equal(t, "bytes 100000-131071/131072", resume.Header.Get(fiber.HeaderContentRange))
			require.True(t, bytes.Equal(apptest.BodyBytes(t, resume), fx.content[100000:]))
			require.Equal(t, checksum, resume.Header.Get(fiber.HeaderETag))

			// The Range bypass must not disturb the cached whole representation.
			again := cacheDownloadExpect(t, app, fx.target, "hit", fiber.StatusOK)
			require.True(t, bytes.Equal(apptest.BodyBytes(t, again), fx.content))
		})
	}
}

// Test_Static_Download_CacheOverMaxBytesStillResumes is the large-file case that
// never enters the cache because the body exceeds MaxBytes; every resume reaches
// static and must still be a 206 with the right segment.
func Test_Static_Download_CacheOverMaxBytesStillResumes(t *testing.T) {
	t.Parallel()
	fx := newDownloadFixture(t, 256*1024)
	app := fiber.New()
	app.Use(cache.New(cache.Config{Expiration: time.Minute, MaxBytes: 4096}))
	app.Use(etag.New())
	app.Get("/dl/*", New(fx.root, Config{ByteRange: true, CacheDuration: -1}))

	full := cacheDownloadExpect(t, app, fx.target, "unreachable", fiber.StatusOK)
	checksum := full.Header.Get(fiber.HeaderETag)
	apptest.BodyBytes(t, full)

	resume := cacheDownloadExpect(t, app, apptest.Req(fiber.MethodGet, fx.target,
		apptest.WithHeader(fiber.HeaderRange, "bytes=200000-"),
		apptest.WithHeader(fiber.HeaderIfRange, checksum)), "unreachable", fiber.StatusPartialContent)
	require.Equal(t, "bytes 200000-262143/262144", resume.Header.Get(fiber.HeaderContentRange))
	require.True(t, bytes.Equal(apptest.BodyBytes(t, resume), fx.content[200000:]))
}

// Test_Static_Download_ETagResumeFS serves the resume round-trip from an io/fs.FS,
// where the validator is streamed through the fs.FS abstraction.
func Test_Static_Download_ETagResumeFS(t *testing.T) {
	t.Parallel()
	content := downloadResumePayload(64 * 1024)
	fsys := fstest.MapFS{"dl/firmware.bin": &fstest.MapFile{Data: content}}
	app := fiber.New()
	app.Use(etag.New())
	app.Get("/dl/*", New("dl", Config{FS: fsys, ByteRange: true, CacheDuration: -1}))
	target := "/dl/firmware.bin"

	full := apptest.Expect(t, app, target, fiber.StatusOK)
	checksum := full.Header.Get(fiber.HeaderETag)
	require.Equal(t, content, apptest.BodyBytes(t, full))

	resp := apptest.Expect(t, app, apptest.Req(fiber.MethodGet, target,
		apptest.WithHeader(fiber.HeaderRange, "bytes=40000-"),
		apptest.WithHeader(fiber.HeaderIfRange, checksum)), fiber.StatusPartialContent)
	require.Equal(t, "bytes 40000-65535/65536", resp.Header.Get(fiber.HeaderContentRange))
	require.Equal(t, content[40000:], apptest.BodyBytes(t, resp))
	require.Equal(t, checksum, resp.Header.Get(fiber.HeaderETag))
}

// cacheDownloadExpect sends target through app and asserts both the X-Cache
// verdict and the status, returning the response with its body unread.
func cacheDownloadExpect(t *testing.T, app *fiber.App, target any, cacheVerdict string, status int) *http.Response {
	t.Helper()
	var req *http.Request
	switch v := target.(type) {
	case string:
		req = apptest.Req(fiber.MethodGet, v)
	case *http.Request:
		req = v
	default:
		t.Fatalf("unsupported target %T", target)
	}
	resp := apptest.Expect(t, app, req, status)
	require.Equal(t, cacheVerdict, resp.Header.Get("X-Cache"), "X-Cache for %s", req.URL.Path)
	return resp
}
