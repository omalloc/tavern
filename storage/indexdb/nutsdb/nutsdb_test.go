package nutsdb_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/indexdb"
	"github.com/omalloc/tavern/storage/indexdb/nutsdb"
)

func TestMissingKeyAndReentrantIteration(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := nutsdb.NewNutsDB(dir, indexdb.NewOption(dir))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Get(ctx, []byte("missing"))
	require.ErrorIs(t, err, storage.ErrKeyNotFound)

	// Cross a page boundary and remove entries during iteration, as in a directory purge.
	const count = 150
	for i := range count {
		key := fmt.Sprintf("a/%03d", i)
		require.NoError(t, db.Set(ctx, []byte(key), &object.Metadata{ID: object.NewID(key)}))
	}
	require.NoError(t, db.Set(ctx, []byte("b/0"), &object.Metadata{ID: object.NewID("b/0")}))
	seen := 0
	require.NoError(t, db.Iterate(ctx, []byte("a/"), func(key []byte, md *object.Metadata) bool {
		require.Equal(t, fmt.Sprintf("a/%03d", seen), string(key))
		require.Equal(t, md.ID.Path(), string(key))
		require.NoError(t, db.Delete(ctx, key))
		seen++
		return true
	}))
	require.Equal(t, count, seen)
	require.True(t, db.Exist(ctx, []byte("b/0")))
}
