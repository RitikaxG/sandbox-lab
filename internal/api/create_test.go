package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RitikaxG/sandbox-lab/internal/pgtest"
	"github.com/RitikaxG/sandbox-lab/internal/runtime"
	"github.com/RitikaxG/sandbox-lab/internal/store"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// fakeRuntime is the Go twin of fakeContainer in Ritika's TS piece: Create waits 100 ms and counts.
type fakeRuntime struct {
	started    atomic.Int64
	mu         sync.Mutex
	containers map[string]string // sandbox ID -> Docker-style state
}

func newFake() *fakeRuntime { return &fakeRuntime{containers: map[string]string{}} }

func (f *fakeRuntime) Create(ctx context.Context, spec runtime.Spec) (string, error) {
	time.Sleep(100 * time.Millisecond)
	f.started.Add(1)
	f.mu.Lock()
	f.containers[spec.SandboxID] = "running"
	f.mu.Unlock()
	return "c-" + spec.SandboxID, nil
}

func (f *fakeRuntime) Find(ctx context.Context, sandboxID string) (string, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.containers[sandboxID]
	if !ok {
		return "", "", false, nil
	}
	return "c-" + sandboxID, state, true, nil
}

func (f *fakeRuntime) Delete(ctx context.Context, runtimeID string) error {
	f.mu.Lock()
	delete(f.containers, runtimeID[len("c-"):])
	f.mu.Unlock()
	return nil
}

func (f *fakeRuntime) Processes(ctx context.Context, runtimeID string) ([]runtime.Proc, error) {
	return []runtime.Proc{{PID: 1, Args: "tini"}, {PID: 7, PPID: 1, Args: "sleep"}}, nil
}

func (f *fakeRuntime) Exec(ctx context.Context, runtimeID string, cmd []string, opts runtime.ExecOpts) (runtime.ExecResult, error) {
	return runtime.ExecResult{}, nil
}

func setup(t *testing.T) (*fakeRuntime, *store.Store, *Server, *httptest.Server) {
	t.Helper()
	db, err := store.Open(context.Background(), pgtest.DB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	rt := newFake()
	srv := New(rt, db)
	ts := httptest.NewServer(srv.Routes())
	t.Cleanup(ts.Close)
	return rt, db, srv, ts
}

type reply struct {
	code int
	sb   store.Sandbox
}

func post(t *testing.T, url, key string) reply {
	req, _ := http.NewRequest("POST", url+"/sandboxes", nil)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return reply{}
	}
	defer resp.Body.Close()
	var r reply
	r.code = resp.StatusCode
	json.NewDecoder(resp.Body).Decode(&r.sb)
	return r
}

// postAll sends n creates at the same moment and waits for every reply.
func postAll(t *testing.T, url string, keys []string) []reply {
	out := make([]reply, len(keys))
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Add(1)
		go func() { defer wg.Done(); out[i] = post(t, url, k) }()
	}
	wg.Wait()
	return out
}

// Ritika's TS test, in Go: same key at the same moment -> one container, same ID. The loser answers while the
// winner's container is still starting, so it sees pending (her prediction, Fri Dec 18).
func TestSameKeyAtTheSameMoment(t *testing.T) {
	rt, _, _, ts := setup(t)
	r := postAll(t, ts.URL, []string{"k1", "k1"})

	if r[0].sb.ID == "" || r[0].sb.ID != r[1].sb.ID {
		t.Errorf("IDs %q and %q, want the same", r[0].sb.ID, r[1].sb.ID)
	}
	if n := rt.started.Load(); n != 1 {
		t.Errorf("containers started = %d, want 1", n)
	}
	first, repeat := r[0], r[1]
	if first.code != http.StatusCreated {
		first, repeat = repeat, first
	}
	if first.code != http.StatusCreated || first.sb.State != store.Running {
		t.Errorf("winner: %d %s, want 201 running", first.code, first.sb.State)
	}
	if repeat.code != http.StatusOK || repeat.sb.State != store.Pending {
		t.Errorf("repeat: %d %s, want 200 pending", repeat.code, repeat.sb.State)
	}
}

// 50 retries with one key at once: still one container.
func TestSameKeyFiftyAtOnce(t *testing.T) {
	rt, db, _, ts := setup(t)
	keys := make([]string, 50)
	for i := range keys {
		keys[i] = "k1"
	}
	r := postAll(t, ts.URL, keys)
	for i := range r {
		if r[i].sb.ID != r[0].sb.ID {
			t.Fatalf("reply %d: ID %q, reply 0: %q", i, r[i].sb.ID, r[0].sb.ID)
		}
	}
	if n := rt.started.Load(); n != 1 {
		t.Errorf("containers started = %d, want 1", n)
	}
	all, _ := db.List(context.Background(), "")
	if len(all) != 1 {
		t.Errorf("records = %d, want 1", len(all))
	}
}

// A retry after the create finished gets the same reply, with no new work.
func TestRetryAfterDone(t *testing.T) {
	rt, _, _, ts := setup(t)
	a := post(t, ts.URL, "k1")
	b := post(t, ts.URL, "k1")
	if a.sb.ID != b.sb.ID || b.code != http.StatusOK || b.sb.State != store.Running {
		t.Errorf("first %d %s, retry %d %s %s", a.code, a.sb.ID, b.code, b.sb.ID, b.sb.State)
	}
	if n := rt.started.Load(); n != 1 {
		t.Errorf("containers started = %d, want 1", n)
	}
}

// Two different keys are two wishes: two sandboxes.
func TestDifferentKeys(t *testing.T) {
	rt, _, _, ts := setup(t)
	r := postAll(t, ts.URL, []string{"k1", "k2"})
	if r[0].sb.ID == r[1].sb.ID {
		t.Errorf("both got %s, want two sandboxes", r[0].sb.ID)
	}
	if n := rt.started.Load(); n != 2 {
		t.Errorf("containers started = %d, want 2", n)
	}
}

// No key: the API can't tell a retry from a second wish, so a retry makes a second container (the L0 behaviour).
func TestNoKeyRetryMakesTwo(t *testing.T) {
	rt, _, _, ts := setup(t)
	postAll(t, ts.URL, []string{"", ""})
	if n := rt.started.Load(); n != 2 {
		t.Errorf("containers started = %d, want 2", n)
	}
}

// Repair after a restart, the three cases in the study notes (section 5), from pending records left by a "crash".
func TestRepairPending(t *testing.T) {
	rt, db, srv, _ := setup(t)
	ctx := context.Background()
	mk := func(id string) {
		sb := store.Sandbox{ID: id, Image: "alpine", Cmd: []string{"sleep", "1"}, State: store.Pending, CreatedAt: time.Now().UTC()}
		if _, _, err := db.Claim(ctx, "key-"+id, sb); err != nil {
			t.Fatal(err)
		}
	}
	mk("none")    // crashed after COMMIT, before the container
	mk("running") // crashed after the container, before "running"
	mk("created") // crashed between Docker's create and start
	rt.containers["running"] = "running"
	rt.containers["created"] = "created"

	if err := srv.Repair(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"none", "running", "created"} {
		sb, err := db.Get(ctx, id)
		if err != nil || sb.State != store.Running || sb.RuntimeID != "c-"+id {
			t.Errorf("%s after repair: %s %q err=%v, want running c-%s", id, sb.State, sb.RuntimeID, err, id)
		}
	}
	// "none" and "created" needed a new container; "running" did not.
	if n := rt.started.Load(); n != 2 {
		t.Errorf("containers started = %d, want 2", n)
	}
}
