package etag

import (
	"errors"
	"fmt"
	"io"
	"math"
	"slices"

	"github.com/gofiber/fiber/v3"
	internaletag "github.com/gofiber/fiber/v3/internal/etag"
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/fiber/v3/internal/headerlist"
	"github.com/gofiber/fiber/v3/internal/headerlookup"
	"github.com/gofiber/fiber/v3/internal/mediatype"
	"github.com/gofiber/fiber/v3/internal/sizedstream"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/bytebufferpool"
)

var (
	weakPrefix = []byte("W/")
	crc32q     = newCRCTable(0xD5828281)
)

// Generate returns a strong ETag for body.
func Generate(body []byte) []byte {
	if uint64(len(body)) > uint64(math.MaxUint32) {
		return nil
	}
	bb := bytebufferpool.Get()
	defer bytebufferpool.Put(bb)
	b := bb.B[:0]
	b = appendStrongETag(b, uint32(len(body)), crc32q.checksum(body)) // #nosec G115 -- length checked above
	return slices.Clone(b)
}

// GenerateReader returns the strong ETag Generate would assign to the bytes read
// from r, streaming them through the same CRC without buffering the whole body.
// It reads until EOF. It returns a nil tag without an error when the stream is
// longer than uint32 bytes, the same size limit Generate places on a body.
func GenerateReader(r io.Reader) ([]byte, error) {
	crc := crcInit()
	var length uint64
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			crc = crc32q.update(crc, buf[:n])
			length += uint64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("etag: read checksum stream: %w", err)
		}
	}
	if length > math.MaxUint32 {
		return nil, nil
	}
	return appendStrongETag(nil, uint32(length), crcFinish(crc)), nil // #nosec G115 -- length checked above
}

// appendStrongETag appends the "<length>-<crc>" strong entity tag to dst, the
// form every Fiber strong ETag uses so headers and the cache keep one value.
func appendStrongETag(dst []byte, length, checksum uint32) []byte {
	dst = append(dst, '"')
	dst = appendUint(dst, length)
	dst = append(dst, '-')
	dst = appendUint(dst, checksum)
	dst = append(dst, '"')
	return dst
}

// GenerateWeak returns a weak ETag for body.
func GenerateWeak(body []byte) []byte {
	tag := Generate(body)
	if tag == nil {
		return nil
	}
	return append(weakPrefix, tag...)
}

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	normalizedHeaderETag := []byte("Etag")

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Return err if next handler returns one
		if err := c.Next(); err != nil {
			return err
		}

		// Never generate ETags for Server-Sent Events or a stream of unknown length: hashing the
		// body would materialize the stream and break real-time delivery.
		if mediatype.IsEventStream(c.Response().Header.ContentType()) ||
			(c.Response().IsBodyStream() && c.Response().Header.ContentLength() < 0) {
			return nil
		}

		// Don't generate ETags for invalid responses
		if c.Res().StatusCode() != fiber.StatusOK {
			return nil
		}
		// Skip ETag if any field line is already present, whatever case the
		// handler spelled the name in — a second line would be a conflicting
		// validator (RFC 9110 Section 8.8.3). Checked before a stream is read,
		// which it then need not be.
		//
		// Both halves of the guard are needed: fasthttp canonicalizes ETag to
		// "Etag", so a store of canonical names still holds a spelling the
		// byte-exact PeekAll(fiber.HeaderETag) misses while normalizing is off.
		respHeader := &c.Response().Header
		if len(fieldname.Lines(respHeader, fiber.HeaderETag, headerlookup.Canonical(c) && fieldname.Canonical(respHeader))) > 0 {
			return nil
		}
		// Body keeps a read error as the body; a stream that fails or delivers other than it declares goes out untagged.
		if c.Response().IsBodyStream() && !sizedstream.Read(c.Response(), c.Response().Header.ContentLength()) {
			return nil
		}
		body := c.Response().Body()
		// Skips ETag if no response body is present
		if len(body) == 0 {
			return nil
		}

		bodyLength := len(body)
		if uint64(bodyLength) > uint64(math.MaxUint32) {
			return c.SendStatus(fiber.StatusRequestEntityTooLarge)
		}

		var etag []byte
		if cfg.Weak {
			etag = GenerateWeak(body)
		} else {
			etag = Generate(body)
		}

		// The ETag header is sent on both 200 and 304 responses (RFC 9110 §15.4.5).
		c.Response().Header.SetCanonical(normalizedHeaderETag, etag)

		// 304 is defined for GET and HEAD only (RFC 9110 §13.1.2); other methods pass through.
		if method := c.Method(); method != fiber.MethodGet && method != fiber.MethodHead {
			return nil
		}

		// Get ETag header from request. If-None-Match is a list field: repeated
		// lines are one combined list (RFC 9110 Section 5.2) and the name
		// matches case-insensitively, agreeing with the core Fresh path.
		clientEtag := headerlist.Join(fieldname.Lines(&c.Request().Header, fiber.HeaderIfNoneMatch, headerlookup.Canonical(c)))

		// Both slices are only read for the duration of the comparison and
		// neither is retained, so the unsafe views cannot outlive them.
		if internaletag.AnyMatch(utils.UnsafeString(clientEtag), utils.UnsafeString(etag)) {
			c.Res().ResetBody()

			return c.SendStatus(fiber.StatusNotModified)
		}

		return nil
	}
}

// appendUint appends n to dst and returns the extended dst.
func appendUint(dst []byte, n uint32) []byte {
	var b [20]byte
	buf := b[:]
	i := len(buf)
	var q uint32
	for n >= 10 {
		i--
		q = n / 10
		buf[i] = '0' + byte(n-q*10) //nolint:gosec // G115: integer overflow conversion uint32 -> byte
		n = q
	}
	i--
	buf[i] = '0' + byte(n)

	dst = append(dst, buf[i:]...)
	return dst
}
