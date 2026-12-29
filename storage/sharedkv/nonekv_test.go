package sharedkv_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/storage/sharedkv"
)

func TestCounterReadFailureDoesNotOverwriteValue(t *testing.T) {
	ctx := t.Context()
	kv := sharedkv.NewMemSharedKV()
	defer kv.Close()
	key := []byte("if/domain/example.org")
	require.NoError(t, kv.Set(ctx, key, []byte{1}))
	_, err := kv.Incr(ctx, key, 1)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, err = kv.Decr(ctx, key, 1)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	got, err := kv.Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, got)
}
