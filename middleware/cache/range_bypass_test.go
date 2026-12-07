package cache

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/apptest"
)

// Test_Cache_RangeRequestForwardsPastWholeEntry pins the cache's range rule: a
// cached whole 200 must never be replayed to a Range request (that would answer
// a resume with the whole file and 200). The Range request reaches the origin,
// is marked unreachable, and the whole entry stays fresh for plain GETs.
func Test_Cache_RangeRequestForwardsPastWholeEntry(t *testing.T) {
	t.Parallel()
	const full = "0123456789abcdefghij"
	var originCalls atomic.Int32
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error {
		originCalls.Add(1)
		if c.Get(fiber.HeaderRange) == "bytes=0-4" {
			c.Set(fiber.HeaderContentRange, "bytes 0-4/20")
			return c.Status(fiber.StatusPartialContent).SendString(full[:5])
		}
		return c.SendString(full)
	})

	cacheTestAExpectBody(t, app, "/", cacheMiss, full)
	cacheTestAExpectBody(t, app, "/", cacheHit, full)
	require.Equal(t, int32(1), originCalls.Load())

	rangeReq := apptest.Req(fiber.MethodGet, "/", apptest.WithHeader(fiber.HeaderRange, "bytes=0-4"))
	resp := cacheTestAExpectStatus(t, app, rangeReq, cacheUnreachable, fiber.StatusPartialContent)
	require.Equal(t, "bytes 0-4/20", resp.Header.Get(fiber.HeaderContentRange))
	require.Equal(t, full[:5], apptest.Body(t, resp))
	require.Equal(t, int32(2), originCalls.Load())

	// The bypass did not end or replace the cached whole representation.
	cacheTestAExpectBody(t, app, "/", cacheHit, full)
	require.Equal(t, int32(2), originCalls.Load())
}

// only-if-cached cannot be satisfied by a cache that does not store ranges: the
// Range guard answers 504 instead of forwarding (RFC 9111 §5.2.1.7).
func Test_Cache_RangeOnlyIfCached(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use(New())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("whole") })

	cacheTestAExpectBody(t, app, "/", cacheMiss, "whole")
	req := apptest.Req(fiber.MethodGet, "/",
		apptest.WithHeader(fiber.HeaderRange, "bytes=0-3"),
		apptest.WithHeader(fiber.HeaderCacheControl, "only-if-cached"))
	resp := apptest.Expect(t, app, req, fiber.StatusGatewayTimeout)
	require.Equal(t, cacheUnreachable, resp.Header.Get("X-Cache"))
}
