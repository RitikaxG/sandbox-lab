package store

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RitikaxG/sandbox-lab/internal/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), pgtest.DB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func newSandbox(id string) Sandbox {
	return Sandbox{ID: id, Image: "alpine", Cmd: []string{"sleep", "1"}, State: Pending, CreatedAt: time.Now().UTC()}
}

// 50 requests claim the same key at once: Postgres lets exactly one win, and the 49 others get the winner's record.
func TestClaimSameKeyFiftyAtOnce(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	const n = 50
	var wg sync.WaitGroup
	won := make([]bool, n)
	ids := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, w, err := s.Claim(ctx, "k1", newSandbox(fmt.Sprintf("sb%02d", i)))
			won[i], ids[i], errs[i] = w, got.ID, err
		}()
	}
	wg.Wait()

	winners := 0
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("request %d: %v", i, errs[i])
		}
		if won[i] {
			winners++
		}
		if ids[i] != ids[0] {
			t.Errorf("request %d got %s, request 0 got %s", i, ids[i], ids[0])
		}
	}
	if winners != 1 {
		t.Errorf("winners = %d, want 1", winners)
	}
	all, err := s.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Errorf("sandbox rows = %d, want 1 (the losers' rows must be rolled back)", len(all))
	}
}

// No key, no claim: two calls make two sandboxes.
func TestClaimNoKey(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if _, won, err := s.Claim(ctx, "", newSandbox(id)); err != nil || !won {
			t.Fatalf("claim %s: won=%v err=%v", id, won, err)
		}
	}
	all, _ := s.List(ctx, "")
	if len(all) != 2 {
		t.Errorf("sandbox rows = %d, want 2", len(all))
	}
}

// Deleting a sandbox forgets its key (ON DELETE CASCADE): the same key then makes a new sandbox.
func TestDeleteForgetsKey(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if _, _, err := s.Claim(ctx, "k1", newSandbox("a")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	got, won, err := s.Claim(ctx, "k1", newSandbox("b"))
	if err != nil || !won || got.ID != "b" {
		t.Fatalf("after delete: got=%s won=%v err=%v, want b, true", got.ID, won, err)
	}
}
