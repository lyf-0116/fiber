package etag

import (
	"bytes"
	"errors"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// GenerateReader streams a file through the same checksum as Generate and must
// yield the identical "<length>-<crc>" token, including across the slicing-by-8
// chunk boundaries and when the reader hands over one byte at a time.
func Test_GenerateReader_MatchesGenerate(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 7, 8, 9, 15, 16, 17, 63, 64, 65, 4096, 4099, 307200} {
		body := bytes.Repeat([]byte("firmware-image-"), (n+14)/15)[:n]
		want := string(Generate(body))
		got, err := GenerateReader(bytes.NewReader(body))
		require.NoError(t, err, "length %d", n)
		require.Equal(t, want, string(got), "whole reader length %d", n)
		got, err = GenerateReader(iotest.OneByteReader(bytes.NewReader(body)))
		require.NoError(t, err, "length %d", n)
		require.Equal(t, want, string(got), "one-byte reader length %d", n)
	}

	wantErr := errors.New("read failed")
	_, err := GenerateReader(readerErr{err: wantErr})
	require.ErrorIs(t, err, wantErr)
}

type readerErr struct{ err error }

func (r readerErr) Read([]byte) (int, error) { return 0, r.err }
