package idempotency

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/redistest"
)

func setupTestStore(t *testing.T) (*RedisStore, *redistest.Server) {
	t.Helper()
	srv := redistest.Start(t)
	cfg := DefaultConfig()
	cfg.LockTTL = 5_000
	cfg.CompletedTTL = 60_000
	return NewRedisStore(srv.Client(t), cfg), srv
}

func TestClaimSingleWinnerUnderConcurrency(t *testing.T) {
	store, _ := setupTestStore(t)
	const n = 100
	var claimed, inProgress, other int32
	var wg sync.WaitGroup
	wg.Add(n)

	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			resp, err := store.Claim(context.Background(), "scope1", "key-race", "hash-abc")
			if err != nil {
				atomic.AddInt32(&other, 1)
				return
			}
			switch resp.Result {
			case ResultClaimed:
				atomic.AddInt32(&claimed, 1)
			case ResultInProgress:
				atomic.AddInt32(&inProgress, 1)
			default:
				atomic.AddInt32(&other, 1)
			}
		}()
	}
	wg.Wait()

	if claimed != 1 {
		t.Fatalf("expected exactly 1 claim, got %d (in_progress=%d other=%d)", claimed, inProgress, other)
	}
	if inProgress != 99 {
		t.Fatalf("expected 99 in_progress, got %d", inProgress)
	}
}

func TestCompleteAndReplay(t *testing.T) {
	store, _ := setupTestStore(t)
	ctx := context.Background()

	claim, err := store.Claim(ctx, "scope1", "key-replay", "hash-1")
	if err != nil || claim.Result != ResultClaimed {
		t.Fatalf("claim failed: %#v %v", claim, err)
	}

	err = store.Complete(ctx, CompleteRequest{
		Scope:      "scope1",
		Key:        "key-replay",
		FenceToken: claim.FenceToken,
		HTTPStatus: 201,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       []byte(`{"order_id":"ord_123"}`),
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}

	replay, err := store.Claim(ctx, "scope1", "key-replay", "hash-1")
	if err != nil {
		t.Fatalf("replay claim: %v", err)
	}
	if replay.Result != ResultReplay {
		t.Fatalf("expected replay, got %v", replay.Result)
	}
	if replay.HTTPStatus != 201 {
		t.Fatalf("expected status 201, got %d", replay.HTTPStatus)
	}
	if string(replay.Body) != `{"order_id":"ord_123"}` {
		t.Fatalf("unexpected body: %s", replay.Body)
	}
}

func TestHashMismatch(t *testing.T) {
	store, _ := setupTestStore(t)
	ctx := context.Background()

	claimA, err := store.Claim(ctx, "scope1", "key-mismatch", "hash-a")
	if err != nil || claimA.Result != ResultClaimed {
		t.Fatal(err)
	}
	err = store.Complete(ctx, CompleteRequest{
		Scope: "scope1", Key: "key-mismatch", FenceToken: claimA.FenceToken, HTTPStatus: 200, Body: []byte("ok"),
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := store.Claim(ctx, "scope1", "key-mismatch", "hash-b")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Result != ResultHashMismatch {
		t.Fatalf("expected hash mismatch, got %v", resp.Result)
	}
}

func TestExpiredLockReclaim(t *testing.T) {
	srv := redistest.Start(t)
	cfg := DefaultConfig()
	cfg.LockTTL = 100
	cfg.CompletedTTL = 60_000
	store := NewRedisStore(srv.Client(t), cfg)
	ctx := context.Background()

	claim, err := store.Claim(ctx, "scope1", "key-expire", "hash-x")
	if err != nil || claim.Result != ResultClaimed {
		t.Fatalf("initial claim: %#v %v", claim, err)
	}

	srv.FastForward(200 * time.Millisecond)

	reclaim, err := store.Claim(ctx, "scope1", "key-expire", "hash-x")
	if err != nil {
		t.Fatal(err)
	}
	if reclaim.Result != ResultClaimed {
		t.Fatalf("expected reclaim (claimed), got %v", reclaim.Result)
	}
}

func TestFenceTokenStaleCompleteRejected(t *testing.T) {
	srv := redistest.Start(t)
	cfg := DefaultConfig()
	cfg.LockTTL = 100
	cfg.CompletedTTL = 60_000
	store := NewRedisStore(srv.Client(t), cfg)
	ctx := context.Background()

	workerA, err := store.Claim(ctx, "scope1", "key-fence", "hash-x")
	if err != nil || workerA.Result != ResultClaimed {
		t.Fatalf("worker A claim: %#v %v", workerA, err)
	}
	staleToken := workerA.FenceToken

	srv.FastForward(200 * time.Millisecond)

	workerB, err := store.Claim(ctx, "scope1", "key-fence", "hash-x")
	if err != nil || workerB.Result != ResultClaimed {
		t.Fatalf("worker B reclaim: %#v %v", workerB, err)
	}

	err = store.Complete(ctx, CompleteRequest{
		Scope: "scope1", Key: "key-fence", FenceToken: staleToken,
		HTTPStatus: 200, Body: []byte("stale"),
	})
	if !errors.Is(err, ErrStaleFence) {
		t.Fatalf("expected ErrStaleFence for stale owner, got %v", err)
	}

	err = store.Complete(ctx, CompleteRequest{
		Scope: "scope1", Key: "key-fence", FenceToken: workerB.FenceToken,
		HTTPStatus: 201, Body: []byte(`{"ok":true}`),
	})
	if err != nil {
		t.Fatalf("valid owner complete: %v", err)
	}
}

func TestFenceTokenStaleFailRejected(t *testing.T) {
	srv := redistest.Start(t)
	cfg := DefaultConfig()
	cfg.LockTTL = 100
	cfg.CompletedTTL = 60_000
	store := NewRedisStore(srv.Client(t), cfg)
	ctx := context.Background()

	workerA, err := store.Claim(ctx, "scope1", "key-fail-fence", "hash-x")
	if err != nil || workerA.Result != ResultClaimed {
		t.Fatalf("worker A claim: %#v %v", workerA, err)
	}
	staleToken := workerA.FenceToken

	srv.FastForward(200 * time.Millisecond)

	workerB, err := store.Claim(ctx, "scope1", "key-fail-fence", "hash-x")
	if err != nil || workerB.Result != ResultClaimed {
		t.Fatalf("worker B reclaim: %#v %v", workerB, err)
	}

	err = store.Fail(ctx, FailRequest{
		Scope: "scope1", Key: "key-fail-fence", FenceToken: staleToken,
		HTTPStatus: 503, Body: []byte("stale"),
	})
	if !errors.Is(err, ErrStaleFence) {
		t.Fatalf("expected ErrStaleFence for stale owner fail, got %v", err)
	}

	err = store.Fail(ctx, FailRequest{
		Scope: "scope1", Key: "key-fail-fence", FenceToken: workerB.FenceToken,
		HTTPStatus: 503, Body: []byte(`{"ok":false}`),
	})
	if err != nil {
		t.Fatalf("valid owner fail: %v", err)
	}
}

func TestFailState(t *testing.T) {
	store, _ := setupTestStore(t)
	ctx := context.Background()

	claim, err := store.Claim(ctx, "scope1", "key-fail", "hash-f")
	if err != nil || claim.Result != ResultClaimed {
		t.Fatal(err)
	}
	err = store.Fail(ctx, FailRequest{
		Scope: "scope1", Key: "key-fail", FenceToken: claim.FenceToken,
		HTTPStatus: 503, Body: []byte(`{"error":"upstream down"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	replay, err := store.Claim(ctx, "scope1", "key-fail", "hash-f")
	if err != nil || replay.Result != ResultReplay {
		t.Fatalf("expected replay of failed response, got %#v", replay)
	}
	if replay.HTTPStatus != 503 {
		t.Fatalf("expected 503, got %d", replay.HTTPStatus)
	}
}

func TestFailedStatusReclaimableAfterLockTTL(t *testing.T) {
	srv := redistest.Start(t)
	cfg := DefaultConfig()
	cfg.LockTTL = 100 // 100ms short lock TTL
	cfg.CompletedTTL = 60_000
	store := NewRedisStore(srv.Client(t), cfg)
	ctx := context.Background()

	claim, err := store.Claim(ctx, "scope1", "key-fail-reclaim", "hash-reclaim")
	if err != nil || claim.Result != ResultClaimed {
		t.Fatalf("initial claim failed: %v", err)
	}

	err = store.Fail(ctx, FailRequest{
		Scope:      "scope1",
		Key:        "key-fail-reclaim",
		FenceToken: claim.FenceToken,
		HTTPStatus: 503,
		Body:       []byte(`{"error":"temporary outage"}`),
	})
	if err != nil {
		t.Fatalf("fail: %v", err)
	}

	// Wait for LockTTL to expire
	time.Sleep(150 * time.Millisecond)

	// Now a retry with the same key should be reclaimable (ResultClaimed), not blocked for 24h
	retryClaim, err := store.Claim(ctx, "scope1", "key-fail-reclaim", "hash-reclaim")
	if err != nil {
		t.Fatalf("reclaim claim err: %v", err)
	}
	if retryClaim.Result != ResultClaimed {
		t.Fatalf("expected ResultClaimed after transient failure expiry, got %v", retryClaim.Result)
	}
	if retryClaim.FenceToken == claim.FenceToken {
		t.Fatal("expected new fence token on reclaim")
	}
}

func TestFingerprintDeterministic(t *testing.T) {
	a := Fingerprint("POST", "/api/orders", "", []byte(`{"a":1}`))
	b := Fingerprint("POST", "/api/orders", "", []byte(`{"a":1}`))
	c := Fingerprint("POST", "/api/orders", "", []byte(`{"a":2}`))
	if a != b || a == c {
		t.Fatalf("fingerprint mismatch: a=%s b=%s c=%s", a, b, c)
	}
}

func TestFingerprintQueryParams(t *testing.T) {
	a := Fingerprint("POST", "/pay", "id=1", []byte(`{}`))
	b := Fingerprint("POST", "/pay", "id=2", []byte(`{}`))
	if a == b {
		t.Fatal("different query params must produce different fingerprints")
	}
	// order-independent
	c := Fingerprint("POST", "/pay", "b=2&a=1", []byte(`{}`))
	d := Fingerprint("POST", "/pay", "a=1&b=2", []byte(`{}`))
	if c != d {
		t.Fatalf("sorted query should match: %s vs %s", c, d)
	}
}

// An upstream response too large to store must still complete the record, so a
// retry replays status and headers instead of re-running the upstream.
func TestCompleteBodyOmitted(t *testing.T) {
	store, srv := setupTestStore(t)
	limit := int(store.cfg.MaxBodyBytes)
	headers := map[string]string{"Content-Type": "application/json"}
	tests := []struct {
		name        string
		body        []byte
		omitFlag    bool
		wantOmitted bool
	}{
		{"inline body stored", []byte(`{"ok":true}`), false, false},
		{"body at limit stored externally", bytes.Repeat([]byte("x"), limit), false, false},
		{"body over limit omitted", bytes.Repeat([]byte("x"), limit+1), false, true},
		{"caller marks body omitted", nil, true, true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			key := fmt.Sprintf("key-omit-%d", i)
			claim, err := store.Claim(ctx, "scope1", key, "hash")
			if err != nil || claim.Result != ResultClaimed {
				t.Fatalf("claim: %#v %v", claim, err)
			}
			if err := store.Complete(ctx, CompleteRequest{
				Scope: "scope1", Key: key, FenceToken: claim.FenceToken,
				HTTPStatus: http.StatusCreated, Headers: headers, Body: tc.body, BodyOmitted: tc.omitFlag,
			}); err != nil {
				t.Fatalf("complete: %v", err)
			}

			replay, err := store.Claim(ctx, "scope1", key, "hash")
			if err != nil || replay.Result != ResultReplay {
				t.Fatalf("expected replay, got %#v %v", replay, err)
			}
			if replay.HTTPStatus != http.StatusCreated || replay.Headers["Content-Type"] != "application/json" {
				t.Fatalf("replay status/headers = %d %v", replay.HTTPStatus, replay.Headers)
			}
			if replay.BodyOmitted != tc.wantOmitted {
				t.Fatalf("BodyOmitted = %v, want %v", replay.BodyOmitted, tc.wantOmitted)
			}
			wantBody := tc.body
			if tc.wantOmitted {
				wantBody = nil
				n, err := srv.Client(t).Exists(ctx, bodyKey("scope1", key)).Result()
				if err != nil || n != 0 {
					t.Fatalf("omitted body must not be stored: exists=%d err=%v", n, err)
				}
				rec, err := store.GetRecord(ctx, "scope1", key)
				if err != nil || rec.BodyRef != "omitted" || rec.Status != StatusCompleted {
					t.Fatalf("admin record = %#v %v", rec, err)
				}
			}
			if !bytes.Equal(replay.Body, wantBody) {
				t.Fatalf("replay body %d bytes, want %d", len(replay.Body), len(wantBody))
			}
		})
	}
}

func TestFailBodyOmittedReplayedDuringLock(t *testing.T) {
	store, _ := setupTestStore(t)
	ctx := context.Background()
	claim, err := store.Claim(ctx, "scope1", "key-fail-omit", "hash")
	if err != nil || claim.Result != ResultClaimed {
		t.Fatalf("claim: %#v %v", claim, err)
	}
	if err := store.Fail(ctx, FailRequest{
		Scope: "scope1", Key: "key-fail-omit", FenceToken: claim.FenceToken,
		HTTPStatus: http.StatusBadGateway, Body: bytes.Repeat([]byte("e"), int(store.cfg.MaxBodyBytes)+1),
	}); err != nil {
		t.Fatalf("fail with oversized body: %v", err)
	}
	replay, err := store.Claim(ctx, "scope1", "key-fail-omit", "hash")
	if err != nil || replay.Result != ResultReplay {
		t.Fatalf("expected replay during lock, got %#v %v", replay, err)
	}
	if replay.HTTPStatus != http.StatusBadGateway || !replay.BodyOmitted || len(replay.Body) != 0 {
		t.Fatalf("replay = %d omitted=%v body=%d", replay.HTTPStatus, replay.BodyOmitted, len(replay.Body))
	}
}

// The body-omitted path writes in the same fenced script: a stale owner still
// cannot complete or fail the record.
func TestBodyOmittedStillFenced(t *testing.T) {
	srv := redistest.Start(t)
	cfg := DefaultConfig()
	cfg.LockTTL = 100
	store := NewRedisStore(srv.Client(t), cfg)
	ctx := context.Background()

	stale, err := store.Claim(ctx, "scope1", "key-omit-fence", "hash")
	if err != nil || stale.Result != ResultClaimed {
		t.Fatalf("claim A: %#v %v", stale, err)
	}
	srv.FastForward(200 * time.Millisecond)
	owner, err := store.Claim(ctx, "scope1", "key-omit-fence", "hash")
	if err != nil || owner.Result != ResultClaimed {
		t.Fatalf("claim B: %#v %v", owner, err)
	}

	if err := store.Complete(ctx, CompleteRequest{
		Scope: "scope1", Key: "key-omit-fence", FenceToken: stale.FenceToken, HTTPStatus: 200, BodyOmitted: true,
	}); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale omitted complete: got %v, want ErrStaleFence", err)
	}
	if err := store.Fail(ctx, FailRequest{
		Scope: "scope1", Key: "key-omit-fence", FenceToken: stale.FenceToken, HTTPStatus: 503, BodyOmitted: true,
	}); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale omitted fail: got %v, want ErrStaleFence", err)
	}
	if err := store.Complete(ctx, CompleteRequest{
		Scope: "scope1", Key: "key-omit-fence", FenceToken: owner.FenceToken, HTTPStatus: 200, BodyOmitted: true,
	}); err != nil {
		t.Fatalf("owner omitted complete: %v", err)
	}
}

// A Complete/Fail whose reply was lost is retried with the same fence; the
// retry must report success, not ErrStaleFence (the record is already stored).
// Another fence is still rejected.
func TestPersistRetrySameFenceIsIdempotent(t *testing.T) {
	store, _ := setupTestStore(t)
	ctx := context.Background()

	done, err := store.Claim(ctx, "scope1", "key-retry-complete", "hash-r")
	if err != nil || done.Result != ResultClaimed {
		t.Fatalf("claim: %#v %v", done, err)
	}
	complete := CompleteRequest{
		Scope: "scope1", Key: "key-retry-complete", FenceToken: done.FenceToken,
		HTTPStatus: 201, Body: []byte(`{"ok":true}`),
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := store.Complete(ctx, complete); err != nil {
			t.Fatalf("complete attempt %d: %v", attempt, err)
		}
	}
	complete.FenceToken = "other-owner"
	if err := store.Complete(ctx, complete); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("complete with another fence: want ErrStaleFence, got %v", err)
	}

	failed, err := store.Claim(ctx, "scope1", "key-retry-fail", "hash-r")
	if err != nil || failed.Result != ResultClaimed {
		t.Fatalf("claim: %#v %v", failed, err)
	}
	fail := FailRequest{
		Scope: "scope1", Key: "key-retry-fail", FenceToken: failed.FenceToken,
		HTTPStatus: 503, Body: []byte(`{"error":"down"}`),
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := store.Fail(ctx, fail); err != nil {
			t.Fatalf("fail attempt %d: %v", attempt, err)
		}
	}
	fail.FenceToken = "other-owner"
	if err := store.Fail(ctx, fail); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("fail with another fence: want ErrStaleFence, got %v", err)
	}
	// A completed record is not turned into a failed one by its own fence.
	if err := store.Fail(ctx, FailRequest{Scope: "scope1", Key: "key-retry-complete", FenceToken: done.FenceToken, HTTPStatus: 503}); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("fail on completed record: want ErrStaleFence, got %v", err)
	}
}

func TestReleaseLetsNextClaimWin(t *testing.T) {
	store, _ := setupTestStore(t)
	ctx := context.Background()

	first, err := store.Claim(ctx, "scope1", "key-release", "hash-r")
	if err != nil || first.Result != ResultClaimed {
		t.Fatalf("claim: %#v %v", first, err)
	}
	req := ReleaseRequest{Scope: "scope1", Key: "key-release", FenceToken: first.FenceToken}
	// A repeat after a lost reply still reports success.
	for attempt := 1; attempt <= 2; attempt++ {
		if err := store.Release(ctx, req); err != nil {
			t.Fatalf("release attempt %d: %v", attempt, err)
		}
	}
	second, err := store.Claim(ctx, "scope1", "key-release", "hash-r")
	if err != nil || second.Result != ResultClaimed {
		t.Fatalf("claim after release must win, got %#v %v", second, err)
	}
}

func TestReleaseStaleFenceKeepsNewerClaim(t *testing.T) {
	srv := redistest.Start(t)
	cfg := DefaultConfig()
	cfg.LockTTL = 100
	store := NewRedisStore(srv.Client(t), cfg)
	ctx := context.Background()

	a, err := store.Claim(ctx, "scope1", "key-release-stale", "hash-r")
	if err != nil || a.Result != ResultClaimed {
		t.Fatalf("claim A: %#v %v", a, err)
	}
	srv.FastForward(200 * time.Millisecond)
	b, err := store.Claim(ctx, "scope1", "key-release-stale", "hash-r")
	if err != nil || b.Result != ResultClaimed {
		t.Fatalf("claim B: %#v %v", b, err)
	}

	err = store.Release(ctx, ReleaseRequest{Scope: "scope1", Key: "key-release-stale", FenceToken: a.FenceToken})
	if !errors.Is(err, ErrStaleFence) {
		t.Fatalf("stale release: want ErrStaleFence, got %v", err)
	}
	third, err := store.Claim(ctx, "scope1", "key-release-stale", "hash-r")
	if err != nil || third.Result != ResultInProgress {
		t.Fatalf("B's claim must survive a stale release, got %#v %v", third, err)
	}
}

func TestReleaseDoesNotDeleteCompletedRecord(t *testing.T) {
	store, _ := setupTestStore(t)
	ctx := context.Background()

	c, err := store.Claim(ctx, "scope1", "key-release-done", "hash-r")
	if err != nil || c.Result != ResultClaimed {
		t.Fatalf("claim: %#v %v", c, err)
	}
	if err := store.Complete(ctx, CompleteRequest{Scope: "scope1", Key: "key-release-done", FenceToken: c.FenceToken, HTTPStatus: 201}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if err := store.Release(ctx, ReleaseRequest{Scope: "scope1", Key: "key-release-done", FenceToken: c.FenceToken}); !errors.Is(err, ErrStaleFence) {
		t.Fatalf("release on completed record: want ErrStaleFence, got %v", err)
	}
	r, err := store.Claim(ctx, "scope1", "key-release-done", "hash-r")
	if err != nil || r.Result != ResultReplay {
		t.Fatalf("completed record must still replay, got %#v %v", r, err)
	}
}
