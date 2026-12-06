package cache_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"go.laravel.com/cache"
)

func TestALockHasOneOwnerAtATime(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		first, second := c.Lock("reports", time.Minute), c.Lock("reports", time.Minute)

		if ok, err := first.Acquire(ctx); !ok || err != nil {
			t.Fatalf("the first acquire returned %v, %v", ok, err)
		}
		if ok, err := first.Acquire(ctx); !ok || err != nil {
			t.Errorf("the owner acquiring its lock again returned %v, %v, want true", ok, err)
		}
		if ok, err := second.Acquire(ctx); ok || err != nil {
			t.Errorf("a second owner acquired a held lock (%v)", err)
		}
		if released, _ := second.Release(ctx); released {
			t.Error("another owner released the lock")
		}

		if released, err := c.RestoreLock("reports", first.Owner()).Release(ctx); !released || err != nil {
			t.Errorf("the restored owner's release returned %v, %v, want true", released, err)
		}
		if ok, err := second.Acquire(ctx); !ok || err != nil {
			t.Errorf("acquiring a released lock returned %v, %v, want true", ok, err)
		}

		if err := first.ForceRelease(ctx); err != nil {
			t.Fatal(err)
		}
		if ok, _ := first.Acquire(ctx); !ok {
			t.Error("a lock was held after a force release")
		}

		expire()
		if ok, err := second.Acquire(ctx); !ok || err != nil {
			t.Errorf("acquiring an expired lock returned %v, %v, want true", ok, err)
		}

		disconnected, cancel := context.WithCancel(ctx)
		cancel()
		if released, err := second.Release(disconnected); !released || err != nil {
			t.Errorf("releasing a lock after its request was cancelled returned %v, %v, want true", released, err)
		}
	})
}

func TestOnlyTheOwnerRefreshesALock(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		owner, other := c.Lock("reports", time.Minute), c.Lock("reports", time.Minute)
		if ok, err := owner.Acquire(ctx); !ok || err != nil {
			t.Fatalf("acquiring returned %v, %v", ok, err)
		}

		if ok, err := owner.Refresh(ctx); !ok || err != nil {
			t.Errorf("the owner's refresh returned %v, %v, want true", ok, err)
		}
		if ok, err := other.Refresh(ctx); ok || err != nil {
			t.Errorf("another owner's refresh returned %v, %v, want false", ok, err)
		}
		if _, err := c.RestoreLock("reports", owner.Owner()).Refresh(ctx); err == nil {
			t.Error("a restored lock refreshed, want an error, since it has no lifetime")
		}

		expire()
		if ok, err := other.Acquire(ctx); !ok || err != nil {
			t.Fatalf("acquiring the expired lock returned %v, %v", ok, err)
		}
		if ok, err := owner.Refresh(ctx); ok || err != nil {
			t.Errorf("refreshing a lock someone else took after it expired returned %v, %v, want false", ok, err)
		}
	})
}

func TestRefreshingALockKeepsItPastItsFirstLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := cache.New(cache.NewMemoryStore(), "app_")
		lock := c.Lock("yearly-reports", time.Minute)
		if ok, _ := lock.Acquire(ctx); !ok {
			t.Fatal("the lock wasn't acquired")
		}

		time.Sleep(50 * time.Second)
		if ok, err := lock.Refresh(ctx); !ok || err != nil {
			t.Fatalf("refreshing returned %v, %v", ok, err)
		}
		time.Sleep(50 * time.Second)

		if ok, _ := c.Lock("yearly-reports", time.Minute).Acquire(ctx); ok {
			t.Error("another owner took the lock 100 seconds in, though it was refreshed at 50")
		}
	})
}

func TestBlockWaitsForALockAndThenGivesUp(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		holder := c.Lock("invoices", time.Minute)
		if ok, _ := holder.Acquire(ctx); !ok {
			t.Fatal("the lock wasn't free")
		}

		err := c.Lock("invoices", time.Minute).Block(ctx, 300*time.Millisecond)
		var timeout *cache.LockTimeoutError
		if !errors.As(err, &timeout) || timeout.StatusCode() != 423 {
			t.Fatalf("Block returned %v, want a LockTimeoutError", err)
		}

		go func() {
			time.Sleep(100 * time.Millisecond)
			_, _ = holder.Release(context.Background())
		}()
		if err := c.Lock("invoices", time.Minute).Block(ctx, 5*time.Second); err != nil {
			t.Errorf("Block didn't take the lock once it was released: %v", err)
		}
	})
}

func TestALockReportsWhetherItIsHeldAndByWhom(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		owner, other := c.Lock("reports", time.Minute), c.Lock("reports", time.Minute)
		if locked, err := owner.IsLocked(ctx); locked || err != nil {
			t.Errorf("a free lock's IsLocked returned %t, %v, want false", locked, err)
		}
		if ok, err := owner.Acquire(ctx); !ok || err != nil {
			t.Fatalf("acquiring returned %t, %v", ok, err)
		}

		if locked, err := other.IsLocked(ctx); !locked || err != nil {
			t.Errorf("a held lock's IsLocked returned %t, %v, want true", locked, err)
		}
		if owned, err := owner.IsOwned(ctx); !owned || err != nil {
			t.Errorf("the owner's IsOwned returned %t, %v, want true", owned, err)
		}
		if owned, err := other.IsOwned(ctx); owned || err != nil {
			t.Errorf("another owner's IsOwned returned %t, %v, want false", owned, err)
		}
		if owned, _ := c.RestoreLock("reports", owner.Owner()).IsOwned(ctx); !owned {
			t.Error("the restored owner doesn't own the lock")
		}

		expire()
		if locked, err := owner.IsLocked(ctx); locked || err != nil {
			t.Errorf("an expired lock's IsLocked returned %t, %v, want false", locked, err)
		}
	})
}

func TestRefreshForExtendsALockPastItsOwnLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := cache.New(cache.NewMemoryStore(), "app_")
		lock := c.Lock("processing", time.Minute)
		if ok, _ := lock.Acquire(ctx); !ok {
			t.Fatal("the lock wasn't acquired")
		}
		if ok, err := c.RestoreLock("processing", lock.Owner()).RefreshFor(ctx, time.Hour); !ok || err != nil {
			t.Fatalf("RefreshFor returned %t, %v", ok, err)
		}

		time.Sleep(30 * time.Minute)
		if ok, _ := c.Lock("processing", time.Minute).Acquire(ctx); ok {
			t.Error("another owner took the lock 30 minutes in, though it was refreshed for an hour")
		}
	})
}

func TestARestoredLockWithNoOwnerCannotReleaseOrRefresh(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, _ func()) {
		ctx := t.Context()
		holder := c.Lock("reports", time.Minute)
		if ok, err := holder.Acquire(ctx); !ok || err != nil {
			t.Fatalf("acquiring returned %t, %v", ok, err)
		}

		empty := c.RestoreLock("reports", "")
		if released, err := empty.Release(ctx); released || err != nil {
			t.Errorf("releasing with an empty owner returned %t, %v, want false, nil", released, err)
		}
		if owned, err := holder.IsOwned(ctx); !owned || err != nil {
			t.Errorf("the holder lost its lock after an empty-owner release (%t, %v)", owned, err)
		}
		if refreshed, err := empty.RefreshFor(ctx, time.Minute); refreshed || err != nil {
			t.Errorf("refreshing a held lock with an empty owner returned %t, %v, want false, nil", refreshed, err)
		}

		if err := empty.ForceRelease(ctx); err != nil {
			t.Fatalf("ForceRelease returned %v", err)
		}
		if refreshed, err := empty.RefreshFor(ctx, time.Minute); refreshed || err != nil {
			t.Errorf("refreshing a free lock with an empty owner returned %t, %v, want false, nil", refreshed, err)
		}
		if ok, err := holder.Acquire(ctx); !ok || err != nil {
			t.Errorf("acquiring after an empty-owner refresh returned %t, %v, want true, nil", ok, err)
		}
	})
}

func TestRunAndBlockRunHoldTheLockWhileTheirFunctionRuns(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, _ func()) {
		ctx := t.Context()

		var called bool
		ran, err := c.Lock("job:1", time.Minute).Run(ctx, func(ctx context.Context) error {
			called = true
			return nil
		})
		if err != nil || !ran || !called {
			t.Fatalf("Run = (%v, %v), called=%v; want (true, nil), called=true", ran, err, called)
		}
		if locked, _ := c.Lock("job:1", time.Minute).IsLocked(ctx); locked {
			t.Fatal("lock was still held after Run returned")
		}

		holder := c.Lock("job:2", time.Minute)
		if ok, err := holder.Acquire(ctx); err != nil || !ok {
			t.Fatalf("Acquire = (%v, %v)", ok, err)
		}
		called = false
		ran, err = c.Lock("job:2", time.Minute).Run(ctx, func(ctx context.Context) error {
			called = true
			return nil
		})
		if err != nil || ran || called {
			t.Fatalf("Run while locked = (%v, %v), called=%v; want (false, nil), called=false", ran, err, called)
		}
		_, _ = holder.Release(ctx)

		func() {
			defer func() { _ = recover() }()
			_, _ = c.Lock("job:panic", time.Minute).Run(ctx, func(ctx context.Context) error {
				panic("boom")
			})
		}()
		if locked, _ := c.Lock("job:panic", time.Minute).IsLocked(ctx); locked {
			t.Fatal("lock was still held after panicking Run")
		}

		holder = c.Lock("job:3", time.Minute)
		if ok, err := holder.Acquire(ctx); err != nil || !ok {
			t.Fatalf("Acquire = (%v, %v)", ok, err)
		}
		go func() {
			time.Sleep(50 * time.Millisecond)
			_, _ = holder.Release(ctx)
		}()
		called = false
		if err := c.Lock("job:3", time.Minute).BlockRun(ctx, time.Second, func(ctx context.Context) error {
			called = true
			return nil
		}); err != nil || !called {
			t.Fatalf("BlockRun = %v, called=%v; want nil, true", err, called)
		}
		if locked, _ := c.Lock("job:3", time.Minute).IsLocked(ctx); locked {
			t.Fatal("lock was still held after BlockRun returned")
		}
	})
}
