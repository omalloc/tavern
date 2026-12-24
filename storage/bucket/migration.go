package bucket

import (
	"context"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
)

type demotionKey struct{}

// StoreMigrated marks only the destination commit, so a disk bucket can
// install a cooldown before the first hit and only if the write succeeded.
func StoreMigrated(ctx context.Context, src, dest storage.Bucket, md *object.Metadata) error {
	from, to := src.StoreType(), dest.StoreType()
	if (from == storage.TypeHot && to == storage.TypeWarm) ||
		(from == storage.TypeWarm && to == storage.TypeCold) {
		ctx = context.WithValue(ctx, demotionKey{}, true)
	}
	return dest.Store(ctx, md)
}

func IsDemotion(ctx context.Context) bool {
	return ctx.Value(demotionKey{}) == true
}
