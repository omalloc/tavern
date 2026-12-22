package http

import (
	stdhttp "net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseContentRangeTotal(t *testing.T) {
	h := stdhttp.Header{"Content-Length": {"4"}}
	cr, err := ParseContentRange(h)
	require.NoError(t, err)
	require.EqualValues(t, 4, cr.ObjSize)

	h.Set("Content-Range", "bytes 4-7/16")
	cr, err = ParseContentRange(h)
	require.NoError(t, err)
	require.EqualValues(t, 16, cr.ObjSize)

	h.Set("Content-Range", "bytes 4-7/*")
	cr, err = ParseContentRange(h)
	require.NoError(t, err)
	require.Equal(t, ContentRange{Start: 4, Length: 7}, cr)

	for _, invalid := range []string{"bytes 4-7/abc", "bytes 4-7/16x", "bytes 4-7/7"} {
		h.Set("Content-Range", invalid)
		_, err = ParseContentRange(h)
		require.Error(t, err, invalid)
	}
}
