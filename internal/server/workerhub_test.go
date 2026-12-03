package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

func claimOne(t *testing.T, h *WorkerHub, worker string) <-chan error {
	t.Helper()
	res := make(chan error, 1)
	go func() {
		_, err := h.RunShard(context.Background(), suite.RemoteJob{Run: "1", Shard: 1, Gen: 1}, nil)
		res <- err
	}()
	if h.claim(context.Background(), worker, 2*time.Second) == nil {
		t.Fatal("the worker was given no shard")
	}
	return res
}

func TestAShardHeldByAWorkerThatHeartbeatsWithoutRunningItIsRequeued(t *testing.T) {
	now := time.Unix(1000, 0)
	h := NewWorkerHub(time.Minute)
	h.now = func() time.Time { return now }
	h.beat("w1", 1)
	res := claimOne(t, h, "w1")

	// a heartbeat right after the claim lists nothing yet: the shard keeps its grace
	h.heartbeat("w1", 1, nil)
	select {
	case err := <-res:
		t.Fatalf("a fresh claim was requeued: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// later the worker still lists nothing (restarted, lost the claim answer): the shard goes back
	now = now.Add(45 * time.Second)
	h.heartbeat("w1", 1, nil)
	select {
	case err := <-res:
		if !errors.Is(err, suite.ErrWorkerLost) {
			t.Fatalf("err = %v, want ErrWorkerLost", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a shard held by a heartbeating worker that does not run it was never requeued")
	}
}

func TestAShardTheWorkerListsAsRunningStaysAssigned(t *testing.T) {
	now := time.Unix(1000, 0)
	h := NewWorkerHub(time.Minute)
	h.now = func() time.Time { return now }
	h.beat("w1", 1)
	res := claimOne(t, h, "w1")
	now = now.Add(45 * time.Second)
	if drop, _ := h.heartbeat("w1", 1, []string{keyOf("1", 1, 1)}); len(drop) != 0 {
		t.Fatalf("drop = %v", drop)
	}
	select {
	case err := <-res:
		t.Fatalf("a shard the worker runs was requeued: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestAdvertisedWorkerCapacityHasAnUpperBound(t *testing.T) {
	h := NewWorkerHub(time.Minute)
	h.beat("w1", 1<<30)
	if lw, _ := h.snapshot("w1"); lw.capacity != store.MaxWorkerCapacity {
		t.Fatalf("capacity = %d", lw.capacity)
	}
}

func TestWorkerCallsAllowAnArtifactTarAsBigAsTheSinkAcceptsAndNothingElseAsBig(t *testing.T) {
	if got := bodyLimit("/worker/v1/shards/r/1/1/artifacts"); got < suite.MaxArtifactBytes {
		t.Fatalf("artifacts limit %d is below what the sink accepts (%d)", got, suite.MaxArtifactBytes)
	}
	if got := bodyLimit("/worker/v1/shards/r/1/1/report"); got >= suite.MaxArtifactBytes {
		t.Fatalf("report limit %d is not small", got)
	}
}

// A heartbeat that was already past the credential check when the worker was revoked must not bring it back: the
// primary refuses it and keeps no live entry for the name.
func TestRevokedWorkerHeartbeatCreatesNothing(t *testing.T) {
	_, srv, _ := workerRig(t)
	tok, _ := srv.d.Store.NewJoinToken(t.Context())
	if _, err := srv.d.Store.Join(t.Context(), tok, "w1", 2); err != nil {
		t.Fatal(err)
	}
	srv.hub.beat("w1", 2)
	if err := srv.d.Store.RevokeWorker(t.Context(), "w1"); err != nil {
		t.Fatal(err)
	}
	srv.hub.dropWorker("w1")

	req := httptest.NewRequest("POST", "/worker/v1/heartbeat", strings.NewReader(`{"capacity":2}`))
	req = req.WithContext(context.WithValue(req.Context(), workerCtxKey{}, "w1"))
	rec := httptest.NewRecorder()
	srv.workerBeat(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("heartbeat of a revoked worker: %d, want 401", rec.Code)
	}
	if _, ok := srv.hub.snapshot("w1"); ok {
		t.Fatal("a heartbeat re-created the revoked worker's live entry")
	}
	srv.hub.mu.Lock()
	_, present := srv.hub.live["w1"]
	srv.hub.mu.Unlock()
	if present {
		t.Fatal("live entry exists for a revoked worker")
	}
}

// A worker that takes a shard at the very end of the claim wait keeps it: the primary must not also answer that nobody
// took it, or the shard runs here and on the worker.
func TestAShardClaimedAsTheClaimWaitEndsRunsOnlyOnTheWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewWorkerHub(time.Minute)
		h.beat("w1", 1)
		type end struct {
			res suite.RemoteResult
			err error
		}
		ended := make(chan end, 1)
		go func() {
			res, err := h.RunShard(context.Background(), suite.RemoteJob{Run: "1", Shard: 1, Gen: 1}, nil)
			ended <- end{res, err}
		}()
		synctest.Wait()

		// The claim reads the clock with the hub locked, before it takes the shard. It stays there until the claim
		// wait ends, and then lets RunShard go on to whatever it does about it.
		h.mu.Lock()
		h.now = func() time.Time {
			h.now = time.Now
			time.Sleep(h.ClaimWait)
			for range 1000 {
				runtime.Gosched()
			}
			return time.Now()
		}
		h.mu.Unlock()
		if h.claim(context.Background(), "w1", time.Second) == nil {
			t.Fatal("the worker was given no shard")
		}
		synctest.Wait()

		a := h.assignmentOf("w1", "1", 1, 1)
		if a == nil {
			t.Fatalf("the worker was given the shard, but RunShard answered %v", (<-ended).err)
		}
		h.finish(a, suite.RemoteResult{ExitCode: 3}, nil)
		if e := <-ended; e.err != nil || e.res.ExitCode != 3 {
			t.Fatalf("RunShard = %+v, %v, want the worker's result", e.res, e.err)
		}
	})
}

// A worker's end that reached the primary before the worker was given up for lost counts: it was told the end was
// taken, so its result must not be dropped and the shard run again.
func TestAnEndThatArrivedBeforeTheWorkerWasLostIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewWorkerHub(time.Minute)
		h.beat("w1", 1)
		type end struct {
			res suite.RemoteResult
			err error
		}
		ended := make(chan end, 1)
		go func() {
			res, err := h.RunShard(context.Background(), suite.RemoteJob{Run: "1", Shard: 1, Gen: 1}, nil)
			ended <- end{res, err}
		}()
		if h.claim(context.Background(), "w1", time.Second) == nil {
			t.Fatal("the worker was given no shard")
		}
		synctest.Wait()

		// RunShard's next check of the worker reads the clock: the end arrives then, and the worker's time is over.
		a := h.assignmentOf("w1", "1", 1, 1)
		h.mu.Lock()
		h.now = func() time.Time {
			h.finish(a, suite.RemoteResult{ExitCode: 3}, nil)
			return time.Now().Add(h.LostAfter)
		}
		h.mu.Unlock()
		if e := <-ended; e.err != nil || e.res.ExitCode != 3 {
			t.Fatalf("RunShard = %+v, %v, want the worker's result", e.res, e.err)
		}
	})
}

// readFunc is a request body that does something when the primary reads it.
type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// A 204 to a worker's end means RunShard returns that result. The primary finds the shard before it reads the end,
// and the shard can be given up in between: then the worker must not be told its end was taken.
func TestShardOutNeverAnswersTakenForAnEndItDrops(t *testing.T) {
	for _, c := range []struct {
		name   string
		giveUp func(h *WorkerHub, cancel context.CancelFunc)
		taken  bool
	}{
		{"nothing happens", func(*WorkerHub, context.CancelFunc) {}, true},
		{"the worker was revoked", func(h *WorkerHub, _ context.CancelFunc) { h.dropWorker("w1") }, false},
		{"the worker went silent", func(h *WorkerHub, _ context.CancelFunc) { time.Sleep(2 * h.LostAfter); synctest.Wait() }, false},
		{"the run was cancelled", func(_ *WorkerHub, cancel context.CancelFunc) { cancel(); synctest.Wait() }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := NewWorkerHub(time.Minute)
				h.beat("w1", 1)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				type end struct {
					res suite.RemoteResult
					err error
				}
				ended := make(chan end, 1)
				go func() {
					res, err := h.RunShard(ctx, suite.RemoteJob{Run: "1", Shard: 1, Gen: 1}, nil)
					ended <- end{res, err}
				}()
				if h.claim(context.Background(), "w1", time.Second) == nil {
					t.Fatal("the worker was given no shard")
				}
				synctest.Wait()

				body := io.MultiReader(readFunc(func([]byte) (int, error) {
					c.giveUp(h, cancel)
					return 0, io.EOF
				}), strings.NewReader(`{"exit":3}`))
				req := httptest.NewRequest("POST", "/", body)
				for k, v := range map[string]string{"run": "1", "shard": "1", "gen": "1", "what": "done"} {
					req.SetPathValue(k, v)
				}
				req = req.WithContext(context.WithValue(req.Context(), workerCtxKey{}, "w1"))
				rec := httptest.NewRecorder()
				(&Server{hub: h}).workerShardOut(rec, req)

				e := <-ended
				taken, got := rec.Code == http.StatusNoContent, e.err == nil && e.res.ExitCode == 3
				if taken != c.taken || got != c.taken {
					t.Fatalf("the worker was answered %d, and RunShard = %+v, %v", rec.Code, e.res, e.err)
				}
			})
		})
	}
}

// A claim that lands while the run is being cancelled: RunShard returns on the cancel, and an end the worker sends
// before the shard is removed must be refused, as it is once the shard has been claimed.
func TestAShardClaimedAsTheRunIsCancelledTakesNoEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewWorkerHub(time.Minute)
		h.beat("w1", 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan error, 1)
		go func() {
			_, err := h.RunShard(ctx, suite.RemoteJob{Run: "1", Shard: 1, Gen: 1}, nil)
			ended <- err
		}()
		synctest.Wait() // RunShard is queued and waits for a claim
		h.mu.Lock()
		a := h.queue[0]
		// claim has taken the shard off the queue and not yet marked it claimed: the run is cancelled then.
		h.now = func() time.Time { cancel(); return time.Now() }
		h.mu.Unlock()
		if h.claim(context.Background(), "w1", time.Second) == nil {
			t.Fatal("the worker was given no shard")
		}
		synctest.Wait()

		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("RunShard = %v, want the cancel", err)
		}
		if h.finish(a, suite.RemoteResult{ExitCode: 3}, nil) {
			t.Fatal("an end was taken for a shard RunShard no longer reads")
		}
	})
}
