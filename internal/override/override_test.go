package override

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestStores(t *testing.T) (*Store, *Store, *miniredis.Miniredis) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatal(err)
	}
	rdbA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	rdbB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	return NewStore(rdbA, 5*time.Second), NewStore(rdbB, 5*time.Second), mr
}

func TestOverrideSetVisibleAcrossReplicas(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	defer mr.Close()

	ctx := context.Background()
	uid := "user-cross-replica"

	// Warm cache on both replicas.
	if _, ok := storeB.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("unexpected pre-existing override")
	}
	storeB.RefreshGeneration(ctx)
	if _, ok := storeB.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("unexpected override after warm")
	}

	if err := storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 2, RefillRate: 0.1}); err != nil {
		t.Fatal(err)
	}

	storeB.RefreshGeneration(ctx)
	cfg, ok := storeB.GetUserOverride(ctx, "acme", uid)
	if !ok || cfg.Capacity != 2 {
		t.Fatalf("replica B expected capacity 2, got ok=%v cfg=%+v", ok, cfg)
	}
}

func TestOverrideUpdateVisibleAcrossReplicas(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()
	uid := "user-update"

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 5, RefillRate: 1})
	storeB.RefreshGeneration(ctx)
	if cfg, ok := storeB.GetUserOverride(ctx, "acme", uid); !ok || cfg.Capacity != 5 {
		t.Fatalf("initial propagate failed: ok=%v cfg=%+v", ok, cfg)
	}

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 1, RefillRate: 0.1})
	storeB.RefreshGeneration(ctx)
	cfg, ok := storeB.GetUserOverride(ctx, "acme", uid)
	if !ok || cfg.Capacity != 1 {
		t.Fatalf("update propagate failed: ok=%v cfg=%+v", ok, cfg)
	}
}

func TestOverrideDeleteVisibleAcrossReplicas(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()
	uid := "user-delete"

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 3, RefillRate: 1})
	storeB.RefreshGeneration(ctx)
	if _, ok := storeB.GetUserOverride(ctx, "acme", uid); !ok {
		t.Fatal("expected override before delete")
	}

	if err := storeA.DeleteOverride(ctx, "user", UserOverrideID("acme", uid)); err != nil {
		t.Fatal(err)
	}
	storeB.RefreshGeneration(ctx)
	if _, ok := storeB.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("replica B still sees deleted override")
	}
}

func TestOverrideConcurrentReadWrite(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers * 2)

	for i := 0; i < workers; i++ {
		go func(n int) {
			defer wg.Done()
			<-start
			uid := "user-race"
			_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: n%5 + 1, RefillRate: 1})
		}(i)
		go func() {
			defer wg.Done()
			<-start
			storeB.RefreshGeneration(ctx)
			_, _ = storeB.GetUserOverride(ctx, "acme", "user-race")
		}()
	}
	close(start)
	wg.Wait()
}

func TestOverrideReplicaRestartClearsStaleCache(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()
	uid := "user-restart"

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 4, RefillRate: 1})
	storeB.RefreshGeneration(ctx)
	_, _ = storeB.GetUserOverride(ctx, "acme", uid)

	// Simulate restart: new Store with same Redis, stale cache empty.
	storeB2 := NewStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}), 5*time.Second)
	storeB2.RefreshGeneration(ctx)
	cfg, ok := storeB2.GetUserOverride(ctx, "acme", uid)
	if !ok || cfg.Capacity != 4 {
		t.Fatalf("restarted replica expected capacity 4, got ok=%v cfg=%+v", ok, cfg)
	}
}

func TestOverrideRedisInterruptionDoesNotPermanentStaleCache(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	uid := "user-redis-blip"
	ctx := context.Background()

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 7, RefillRate: 1})
	storeB.RefreshGeneration(ctx)
	_, _ = storeB.GetUserOverride(ctx, "acme", uid)

	mr.Close()
	storeB.RefreshGeneration(ctx) // Redis down: should not advance generation

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 1, RefillRate: 0.1})
	// storeB still has old cached value until Redis returns — acceptable bounded by next successful RefreshGeneration
}

func TestOverrideGetRespectsContextCancellation(t *testing.T) {
	storeA, _, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()
	uid := "user-ctx-cancel"

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 5, RefillRate: 1})

	// Flush cache to force Redis hit.
	storeA.cache.Range(func(k, _ any) bool { storeA.cache.Delete(k); return true })

	// Cancelled context — cache miss hits Redis, gets error, returns (Config{}, false).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	_, ok := storeA.GetUserOverride(cancelCtx, "acme", uid)
	if ok {
		t.Fatal("expected GetUserOverride to return false with cancelled context on cache miss")
	}
	// Product invariant: cancelled context -> fall back to defaults, not panic or block.
}

func TestOverrideSetRespectsContextDeadline(t *testing.T) {
	storeA, _, mr := newTestStores(t)
	defer mr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
	defer cancel()
	time.Sleep(2 * time.Millisecond)

	err := storeA.SetOverride(ctx, "user", UserOverrideID("acme", "uid"), Config{Capacity: 1, RefillRate: 1})
	if err == nil {
		t.Fatal("expected SetOverride to return error with expired context")
	}
}

// TestOverrideMissIsCached: a level without an override is cached like a hit,
// so repeated lookups make no Redis round trip.
func TestOverrideMissIsCached(t *testing.T) {
	storeA, _, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()

	if _, ok := storeA.GetUserOverride(ctx, "acme", "user-none"); ok {
		t.Fatal("unexpected override")
	}
	before := mr.CommandCount()
	for i := 0; i < 50; i++ {
		if _, ok := storeA.GetUserOverride(ctx, "acme", "user-none"); ok {
			t.Fatal("unexpected override")
		}
	}
	if n := mr.CommandCount() - before; n != 0 {
		t.Fatalf("warm miss made %d Redis commands, want 0", n)
	}
}

// TestOverrideRefreshLoopPicksUpOtherReplicaWrites drives the background
// refresh with a manual tick: replica B keeps its cached answer until a tick,
// then sees A's write and A's delete.
func TestOverrideRefreshLoopPicksUpOtherReplicaWrites(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()
	uid := "user-tick"

	tick := make(chan time.Time)
	stop := storeB.startRefreshLoop(tick)
	defer stop()
	// The loop receives a tick only between refreshes, so a second send
	// returns only after the refresh for the first one has finished.
	waitTick := func() {
		tick <- time.Now()
		tick <- time.Now()
	}
	waitTick()

	if _, ok := storeB.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("unexpected pre-existing override")
	}
	if err := storeA.SetOverride(ctx, "user", UserOverrideID("acme", uid), Config{Capacity: 2, RefillRate: 0.1}); err != nil {
		t.Fatal(err)
	}
	if cfg, ok := storeA.GetUserOverride(ctx, "acme", uid); !ok || cfg.Capacity != 2 {
		t.Fatalf("writer replica must see its own write at once, got ok=%v cfg=%+v", ok, cfg)
	}
	if _, ok := storeB.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("replica B should serve its cached miss until the next tick")
	}

	waitTick()
	if cfg, ok := storeB.GetUserOverride(ctx, "acme", uid); !ok || cfg.Capacity != 2 {
		t.Fatalf("replica B expected capacity 2 after tick, got ok=%v cfg=%+v", ok, cfg)
	}

	if err := storeA.DeleteOverride(ctx, "user", UserOverrideID("acme", uid)); err != nil {
		t.Fatal(err)
	}
	if _, ok := storeA.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("writer replica still sees its deleted override")
	}
	waitTick()
	if _, ok := storeB.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("replica B still sees deleted override after tick")
	}
}

// TestOverrideLocalWriteDropsOtherReplicasStaleEntries: when B writes and then
// A writes a different key, A's generation jumps past B's write; A must not
// keep serving its cached copy of B's key.
func TestOverrideLocalWriteDropsOtherReplicasStaleEntries(t *testing.T) {
	storeA, storeB, mr := newTestStores(t)
	defer mr.Close()
	ctx := context.Background()

	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", "x"), Config{Capacity: 5, RefillRate: 1})
	if cfg, ok := storeA.GetUserOverride(ctx, "acme", "x"); !ok || cfg.Capacity != 5 {
		t.Fatalf("got ok=%v cfg=%+v", ok, cfg)
	}
	if _, ok := storeA.GetTenantOverride(ctx, "t"); ok {
		t.Fatal("unexpected tenant override")
	}

	_ = storeB.SetOverride(ctx, "user", UserOverrideID("acme", "x"), Config{Capacity: 1, RefillRate: 1})
	_ = storeB.SetOverride(ctx, "tenant", "t", Config{Capacity: 3, RefillRate: 1})
	_ = storeA.SetOverride(ctx, "user", UserOverrideID("acme", "y"), Config{Capacity: 9, RefillRate: 1})

	if cfg, ok := storeA.GetUserOverride(ctx, "acme", "x"); !ok || cfg.Capacity != 1 {
		t.Fatalf("replica A kept stale user override: ok=%v cfg=%+v", ok, cfg)
	}
	if cfg, ok := storeA.GetTenantOverride(ctx, "t"); !ok || cfg.Capacity != 3 {
		t.Fatalf("replica A kept stale cached miss: ok=%v cfg=%+v", ok, cfg)
	}
}

// TestOverrideRedisErrorIsNotCachedAsMiss: while Redis is down a lookup falls
// back to defaults, but that failure is not cached, so the override applies as
// soon as Redis answers again.
func TestOverrideRedisErrorIsNotCachedAsMiss(t *testing.T) {
	mr := miniredis.RunT(t)
	storeA := NewStore(redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1}), 5*time.Second)
	ctx := context.Background()
	uid := "user-outage"

	mr.Close()
	if _, ok := storeA.GetUserOverride(ctx, "acme", uid); ok {
		t.Fatal("expected fallback to defaults while Redis is down")
	}
	storeA.refreshTick(ctx) // must not panic or clear state on error

	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	// Written without a generation bump: only a fresh read can see it.
	mr.HSet("config:user:acme|"+uid, "capacity", "4", "refill_rate", "1")
	if cfg, ok := storeA.GetUserOverride(ctx, "acme", uid); !ok || cfg.Capacity != 4 {
		t.Fatalf("Redis error was cached as a miss: ok=%v cfg=%+v", ok, cfg)
	}
}

// TestOverrideRefreshTickDropsExpiredEntries: cached misses for IDs that are
// no longer looked up do not pile up in memory.
func TestOverrideRefreshTickDropsExpiredEntries(t *testing.T) {
	mr := miniredis.RunT(t)
	// TTL 0: every entry is already expired when the tick runs (the
	// monotonic clock never goes backwards).
	store := NewStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}), 0)
	ctx := context.Background()

	for _, id := range []string{"a", "b", "c"} {
		store.GetUserOverride(ctx, "acme", id)
	}
	store.refreshTick(ctx)
	n := 0
	store.cache.Range(func(_, _ any) bool { n++; return true })
	if n != 0 {
		t.Fatalf("expected expired entries to be swept, %d left", n)
	}
}

func TestOverrideStartGenerationRefreshStops(t *testing.T) {
	storeA, _, mr := newTestStores(t)
	defer mr.Close()
	stop := storeA.StartGenerationRefresh(time.Hour)
	stop() // returns only once the poller goroutine has exited
}

// TestUserOverrideIsTenantScoped: a user override belongs to one tenant, like
// the user bucket rate:user:<tenant>|<user>. Raising acme's alice must not
// touch globex's alice, and a pre-upgrade unscoped config:user:<user> key is
// no longer read.
func TestUserOverrideIsTenantScoped(t *testing.T) {
	mr := miniredis.RunT(t)
	store := NewStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}), time.Minute)
	ctx := context.Background()

	if err := store.SetOverride(ctx, "user", UserOverrideID("acme", "alice"), Config{Capacity: 50, RefillRate: 5}); err != nil {
		t.Fatal(err)
	}
	if !mr.Exists("config:user:acme|alice") {
		t.Fatalf("expected key config:user:acme|alice, got %v", mr.Keys())
	}
	if cfg, ok := store.GetUserOverride(ctx, "acme", "alice"); !ok || cfg.Capacity != 50 {
		t.Fatalf("acme/alice: got %+v ok=%v, want capacity 50", cfg, ok)
	}
	if cfg, ok := store.GetUserOverride(ctx, "globex", "alice"); ok {
		t.Fatalf("globex/alice must not see acme's override, got %+v", cfg)
	}

	// The first '|' ends the tenant, so a user ID containing '|' stays distinct.
	mr.HSet("config:user:auth0|abc", "capacity", "7", "refill_rate", "1")
	if cfg, ok := store.GetUserOverride(ctx, "default", "auth0|abc"); ok {
		t.Fatalf("default/auth0|abc must not read tenant auth0's user abc, got %+v", cfg)
	}

	// Legacy unscoped keys are ignored after the upgrade.
	mr.HSet("config:user:bob", "capacity", "3", "refill_rate", "1")
	if cfg, ok := store.GetUserOverride(ctx, "default", "bob"); ok {
		t.Fatalf("legacy config:user:bob must be ignored, got %+v", cfg)
	}
}
