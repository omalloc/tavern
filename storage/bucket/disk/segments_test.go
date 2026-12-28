package disk

import (
	"testing"

	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/stretchr/testify/require"
)

func TestWritebackSegments(t *testing.T) {
	s := newSegments(100)
	var keys []object.IDHash
	for _, path := range []string{"a", "b", "c", "d"} {
		md := &object.Metadata{ID: object.NewID(path), BlockSize: 16, Size: 20}
		md.Chunks.Set(0)
		md.Chunks.Set(1)
		s.track(md)
		require.EqualValues(t, 20, s.windowBytes)
		keys = append(keys, md.ID.Hash())
		if path == "d" {
			s.Get(keys[0])
		}
		s.Get(md.ID.Hash())
	}
	require.EqualValues(t, 60, s.protectedBytes)
	require.EqualValues(t, 20, s.windowBytes)
	require.False(t, s.overLimit())
	key, ok := s.LeastUsed(object.IDHash{})
	require.True(t, ok)
	require.Equal(t, keys[1], key)
	tail := &object.Metadata{ID: object.NewID("tail"), BlockSize: 16, Size: 23}
	tail.Chunks.Set(1)
	s.track(tail)
	require.True(t, s.overLimit())
	require.EqualValues(t, 27, s.windowBytes)
	require.True(t, s.Remove(key))
	require.False(t, s.overLimit())
	require.Equal(t, []object.IDHash{keys[3], keys[0]}, s.TopK(2))
	for _, k := range keys {
		s.Remove(k)
	}
	require.Zero(t, s.protectedBytes)
	require.EqualValues(t, 7, s.windowBytes)
}
