package disk

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
)

func TestPromotionWidth(t *testing.T) {
	require.Equal(t, 4096, promotionWidth(10))
	require.Equal(t, 10000, promotionWidth(10000))
	require.Equal(t, 262144, promotionWidth(10_000_000))
}

type blockedPromotions struct {
	storage.Migration
	slots   chan struct{}
	started chan *object.ID
	finish  chan error
}

var _ storage.PromotionPolicy = (*blockedPromotions)(nil)
var _ storage.Migration = (*blockedPromotions)(nil)

func (p *blockedPromotions) CanPromote(layer string) bool { return layer == storage.TypeCold }

func (p *blockedPromotions) TryAcquirePromotion() bool {
	select {
	case p.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (p *blockedPromotions) ReleasePromotion() { <-p.slots }

func (p *blockedPromotions) Promote(_ context.Context, id *object.ID, _ storage.Bucket) error {
	p.started <- id
	return <-p.finish
}

func TestPromotionRequiresDestination(t *testing.T) {
	p := &blockedPromotions{}
	for _, layer := range []string{storage.TypeWarm, storage.TypeHot} {
		d, _ := evictionFixture(t, 0, 10_000_000)
		d.storeType = layer
		d.opt.Migration = &storage.MigrationConfig{Enabled: true}
		require.NoError(t, d.SetMigration(p))
		require.Nil(t, d.hkPromote)
		require.Nil(t, d.promoting)
		require.Same(t, p, d.migration, "demotion must remain available")
	}
}

func TestPromotionCountsTouchesOncePerWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, db := evictionFixture(t, 0, 100)
		d.storeType = storage.TypeCold
		d.opt.Migration = &storage.MigrationConfig{Enabled: true, Promote: storage.PromoteConfig{
			MinHits: 2, Window: time.Minute,
		}}
		p := &blockedPromotions{
			slots:   make(chan struct{}, 1),
			started: make(chan *object.ID, 4),
			finish:  make(chan error),
		}
		defer close(p.finish)
		require.NoError(t, d.SetMigration(p))
		id := object.NewID("http://example.org/object")
		md := &object.Metadata{ID: id, LastRefUnix: time.Now().Unix()}
		db.entries[string(id.Bytes())] = md
		d.track(md, false)

		hit := func() {
			_, err := d.Lookup(t.Context(), id)
			require.NoError(t, err)
			d.Touch(t.Context(), id)
			synctest.Wait()
		}
		hit()
		require.Empty(t, p.started)
		time.Sleep(time.Minute)
		hit()
		require.Empty(t, p.started)
		hit()
		require.Len(t, p.started, 1)
	})
}

func TestPromotionAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &blockedPromotions{
			slots:   make(chan struct{}, 3),
			started: make(chan *object.ID, 16),
			finish:  make(chan error),
		}
		defer close(p.finish)
		source := func() *diskBucket {
			d, _ := evictionFixture(t, 0, 100)
			d.storeType = storage.TypeCold
			d.opt.Migration = &storage.MigrationConfig{Enabled: true, Promote: storage.PromoteConfig{MinHits: 1}}
			require.NoError(t, d.SetMigration(p))
			return d
		}
		first, second := source(), source()
		touch := func(d *diskBucket, path string) {
			id := object.NewID(path)
			d.track(&object.Metadata{ID: id, LastRefUnix: time.Now().Unix()}, false)
			d.Touch(t.Context(), id)
		}

		touch(first, "a")
		touch(first, "a") // duplicate
		touch(first, "b")
		touch(first, "c") // source full
		touch(second, "d")
		touch(second, "e") // shared limit full
		synctest.Wait()
		require.Len(t, p.started, 3)
		require.Len(t, first.promoting, 2)
		require.Len(t, second.promoting, 1)
		require.Len(t, p.slots, 3)

		// Both errors and successful copies must release their slot and key.
		p.finish <- errors.New("write failed")
		p.finish <- nil
		p.finish <- nil
		synctest.Wait()
		require.Empty(t, first.promoting)
		require.Empty(t, second.promoting)
		require.Empty(t, p.slots)
		require.Len(t, p.started, 3, "saturated attempts must not queue")

		touch(first, "c")
		touch(second, "e")
		synctest.Wait()
		require.Len(t, p.started, 5)
		require.Len(t, p.slots, 2)

		closed := make(chan error, 1)
		go func() { closed <- first.Close() }()
		synctest.Wait()
		require.Empty(t, closed, "Close must wait for the in-flight copy")
		require.ErrorIs(t, first.SetMigration(p), os.ErrClosed)
		first.Touch(t.Context(), object.NewID("a"))
		synctest.Wait()
		require.Len(t, p.started, 5)
		p.finish <- nil
		p.finish <- nil
		synctest.Wait()
		require.NoError(t, <-closed)
		require.Empty(t, p.slots)
	})
}

func TestDemotionCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		src, srcDB := evictionFixture(t, 0, 100)
		src.storeType = storage.TypeWarm
		d, _ := evictionFixture(t, 0, 100)
		d.storeType = storage.TypeCold
		d.opt.Migration = &storage.MigrationConfig{Enabled: true, Promote: storage.PromoteConfig{
			MinHits: 2, Window: time.Minute, Cooldown: 10 * time.Second,
		}}
		p := &blockedPromotions{
			slots:   make(chan struct{}, 1),
			started: make(chan *object.ID, 1),
			finish:  make(chan error),
		}
		defer close(p.finish)
		require.NoError(t, d.SetMigration(p))
		id := object.NewID("http://example.org/demoted")
		md := &object.Metadata{ID: id, LastRefUnix: time.Now().Unix()}
		srcDB.entries[string(id.Bytes())] = md
		d.hkPromote.Add(id.Bytes()) // Heat from the previous stay in cold.
		d.paused.Store(true)
		require.ErrorIs(t, src.Migrate(ctx, id, d), os.ErrClosed)
		require.Zero(t, d.cooldowns.Len())
		require.EqualValues(t, 1, d.hkPromote.Query(id.Bytes()))
		d.paused.Store(false)
		require.NoError(t, src.Migrate(ctx, id, d))
		require.Zero(t, d.hkPromote.Query(id.Bytes()))

		time.Sleep(9 * time.Second)
		require.NoError(t, d.Store(ctx, md)) // A refresh must not reset the deadline.
		for range 10 {
			d.Touch(ctx, id)
		}
		synctest.Wait()
		require.Empty(t, p.started)
		require.Empty(t, p.slots)
		require.Zero(t, d.hkPromote.Query(id.Bytes()))
		require.EqualValues(t, 10, d.cache.Peek(id.Hash()).Refs())

		time.Sleep(time.Second)
		d.Touch(ctx, id)
		synctest.Wait()
		require.Empty(t, p.started)
		require.Equal(t, 0, d.cooldowns.Len())
		d.Touch(ctx, id)
		synctest.Wait()
		require.Len(t, p.started, 1)
	})
}

func TestCooldownCapacity(t *testing.T) {
	d, _ := evictionFixture(t, 0, 10_000_000)
	d.storeType = storage.TypeCold
	d.opt.Migration = &storage.MigrationConfig{Enabled: true, Promote: storage.PromoteConfig{
		Cooldown: time.Minute, MinHits: 10,
	}}
	require.NoError(t, d.SetMigration(&blockedPromotions{}))
	require.Equal(t, maxCooldownEntries, d.cooldowns.UpperBound)
	d.cooldowns.UpperBound, d.cooldowns.LowerBound = 2, 2
	a := &object.Metadata{ID: object.NewID("a"), LastRefUnix: time.Now().Unix()}
	b := &object.Metadata{ID: object.NewID("b"), LastRefUnix: a.LastRefUnix}
	c := &object.Metadata{ID: object.NewID("c"), LastRefUnix: a.LastRefUnix}
	d.track(a, true)
	d.track(b, true)
	d.Touch(t.Context(), a.ID)
	d.track(c, true)
	require.Equal(t, 2, d.cooldowns.Len())
	require.Nil(t, d.cooldowns.Peek(a.ID.Hash()), "hits must not extend the oldest cooldown")
	require.Equal(t, 3, d.cache.Len(), "dropping a cooldown must not evict an object")
}

func TestCooldownSurvivesPromotionWindowReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		d, _ := evictionFixture(t, 0, 100)
		d.storeType = storage.TypeCold
		d.opt.Migration = &storage.MigrationConfig{Enabled: true, Promote: storage.PromoteConfig{
			Window: time.Second, Cooldown: time.Minute, MinHits: 10,
		}}
		require.NoError(t, d.SetMigration(&blockedPromotions{}))
		md := &object.Metadata{ID: object.NewID("a"), LastRefUnix: time.Now().Unix()}
		other := &object.Metadata{ID: object.NewID("b"), LastRefUnix: md.LastRefUnix}
		d.track(md, true)
		d.track(other, false)
		time.Sleep(2 * time.Second)
		d.Touch(ctx, other.ID)
		d.Touch(ctx, md.ID)
		require.EqualValues(t, 1, d.hkPromote.Query(other.ID.Bytes()))
		require.Zero(t, d.hkPromote.Query(md.ID.Bytes()))

		require.NoError(t, d.Remove(ctx, md.ID))
		require.Zero(t, d.cooldowns.Len())
		d.track(md, false)
		d.Touch(ctx, md.ID)
		require.EqualValues(t, 1, d.hkPromote.Query(md.ID.Bytes()))
		require.NoError(t, d.SetMigration(nil))
		require.Nil(t, d.cooldowns)
	})
}
