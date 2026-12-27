package suite

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/store"
)

func waiting(ids ...*job) (out []string) {
	for _, j := range ids {
		out = append(out, j.id)
	}
	return out
}

// Runs put first go ahead of the ones that wait, in their own order, and nobody is passed for ever.
func TestTheLine(t *testing.T) {
	q := &suiteQueue{running: &job{id: "0", rank: 100}}
	add := func(id string, rank float64, first bool) { q.add(&job{id: id, rank: rank, first: first}) }
	add("1", 100, false) // the same millisecond as the one that runs
	add("2", 105, false)
	add("3", 106, true)
	add("4", 107, true)
	if got := waiting(q.waiting...); !slices.Equal(got, []string{"3", "4", "1", "2"}) {
		t.Fatalf("line = %v", got)
	}
	add("5", 108, true)
	add("6", 109, true) // 1 and 2 have been passed three times
	add("7", 110, false)
	if got := waiting(q.waiting...); !slices.Equal(got, []string{"3", "4", "5", "1", "2", "6", "7"}) {
		t.Fatalf("line = %v", got)
	}
	last := q.running.rank
	for _, j := range q.waiting {
		if j.rank <= last {
			t.Fatalf("the rank of %s (%v) does not say its place: the one before has %v", j.id, j.rank, last)
		}
		last = j.rank
	}
}

// A run that leaves the line before its turn passed nobody: every save of `localci watch` replaces the run that waits, and
// the last one is still ahead.
func TestARunThatIsReplacedPassedNobody(t *testing.T) {
	full := &job{id: "full", rank: 101}
	q := &suiteQueue{running: &job{id: "0", rank: 100}, waiting: []*job{full}}
	var last *job
	for i := range 5 * maxPassed {
		if last != nil && !q.remove(last) {
			t.Fatal("not in line")
		}
		last = &job{id: "watch", rank: float64(200 + i), first: true}
		q.add(last)
		if q.waiting[0] != last || full.passed != 1 || last.rank >= full.rank {
			t.Fatalf("save %d: line = %v, passed %d", i, waiting(q.waiting...), full.passed)
		}
	}
}

// A held runner starts nothing. Closed, it leaves its line to the next one, with the ids, the order and the requests.
func TestAHeldLineSurvivesTheServer(t *testing.T) {
	f := newRig(t, fakeSuite(""), []string{"pass1", "pass2"}, 4)
	r := f.r
	ctx := context.Background()
	r.Hold(true)
	submit := func(req Request) string {
		t.Helper()
		req.Suite = "e2e"
		id, err := r.Submit(req)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := submit(Request{RequestedBy: "ana", Trigger: "manual"})
	b := submit(Request{Tests: Filter{Grep: "pass1"}, First: true, Mode: ModeSlow, MaxShards: 2})
	gone := submit(Request{Trigger: "manual"})
	if err := f.st.PutRequest(ctx, gone, []byte("not json")); err != nil {
		t.Fatal(err)
	}
	f.st.Park(ctx, gone) // a request nobody can read
	r.Cancel(gone)
	f.st.SetRunState(ctx, gone, store.StateQueued, "")
	if r.Busy() != 0 {
		t.Fatal("a held runner started a run")
	}
	r.Close()
	for _, id := range []string{a, b} {
		if run, _ := f.st.Run(ctx, id); run.State != store.StateQueued {
			t.Fatalf("run %s is %s, want it still queued", id, run.State)
		}
	}

	d := r.d
	d.API = ""
	next, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.Hold(true)
	back, dropped, err := next.Restore(ctx)
	if len(dropped) != 1 || dropped[0].ID != gone || dropped[0].Reason == "" {
		t.Errorf("dropped = %+v, want %s", dropped, gone)
	}
	if err != nil || len(back) != 2 || back[0].ID != b || back[1].ID != a {
		t.Fatalf("restored = %+v, %v; want %s then %s", back, err, b, a)
	}
	if back[0].Tests.Grep != "pass1" || back[0].Mode != ModeSlow || back[0].MaxShards != 2 || back[1].RequestedBy != "ana" {
		t.Errorf("the requests changed: %+v", back)
	}
	q := next.queues["e2e"]
	if !q.waiting[0].first || q.waiting[1].passed != 1 {
		t.Errorf("the line forgot who goes first (%v) and who was passed (%d)", q.waiting[0].first, q.waiting[1].passed)
	}
	if left, _ := f.st.Parked(ctx); len(left) != 0 {
		t.Errorf("still parked: %v", left)
	}
	next.Hold(false)
	for _, id := range []string{b, a} {
		run, err := next.Wait(ctx, id)
		if err != nil || run.State != store.StatePassed {
			t.Errorf("run %s = %+v, %v", id, run, err)
		}
	}
}

// A newer run of `localci watch` on the same files replaces the last; one of somebody else's checkout does not.
func TestWatchRunsReplaceEachOther(t *testing.T) {
	at := func(dir, grep string) string {
		return supersedeKey(Request{Trigger: WatchTrigger, Heads: []Head{{Dir: dir}}, Tests: Filter{Grep: grep}})
	}
	first, second := at("/a", ""), at("/a", "")
	if first == "" || first != second || first == at("/b", "") || first == at("/a", "x") {
		t.Error("wrong runs replace each other")
	}
	if supersedeKey(Request{Trigger: "manual", Heads: []Head{{Dir: "/a"}}}) != "" {
		t.Error("a run asked for by hand is replaced")
	}
}

// A filter too long to keep whole still tells two sets of tests apart.
func TestStoredFilterOfManyFiles(t *testing.T) {
	files := func(last string) Filter {
		return Filter{Files: append(slices.Repeat([]string{"tests/a-spec-with-a-long-name.spec.ts"}, 12), last)}
	}
	a, b := storedFilter(files("x")), storedFilter(files("y"))
	if a == b || a != storedFilter(files("x")) || len(a) > 330 {
		t.Errorf("%q and %q", a, b)
	}
	if got := storedFilter(Filter{Files: []string{"a"}}); got != "a" {
		t.Errorf("a short one = %q", got)
	}
}

// Runs that were let go for a while, because the restart has to wait, still survive it.
func TestALineThatWasLetGoSurvivesTheServer(t *testing.T) {
	f := newRig(t, fakeSuite(""), []string{"pass1"}, 4)
	f.r.Hold(true)
	f.r.Hold(false)
	var ids []string
	for range 2 {
		id, err := f.r.Submit(Request{Suite: "e2e", Trigger: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for f.r.Busy() == 0 {
		time.Sleep(time.Millisecond)
	}
	f.r.Close()
	for i, want := range []string{store.StateCancelled, store.StateQueued} {
		if run, _ := f.st.Run(t.Context(), ids[i]); run.State != want {
			t.Errorf("run %d is %s, want %s", i, run.State, want)
		}
	}
	if left, _ := f.st.Parked(t.Context()); len(left) != 1 {
		t.Errorf("parked: %v", left)
	}
}
