package store

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/example/ephemeral-platform/internal/environment"
)

// Set TEST_DATABASE_URL to a disposable PostgreSQL database to run these tests.
func newTestPostgresStore(t *testing.T) *PostgresStore {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	s, err := NewPostgresStore(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`TRUNCATE environments`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestPostgresCreateSerializesAdmission(t *testing.T) {
	s := newTestPostgresStore(t)
	ctx := context.Background()
	admit := func(active []*environment.Environment, candidate *environment.Environment) error {
		if len(active) >= 3 {
			return fmt.Errorf("quota reached")
		}
		candidate.RoutingPriority = 1000 + len(active)
		return nil
	}
	now := time.Now().UTC()
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			item := &environment.Environment{
				ID: fmt.Sprintf("env-%d", i), IdempotencyKey: fmt.Sprintf("key-%d", i),
				Status: environment.StatusRequested, DesiredState: environment.DesiredReady,
				CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour), NextAttemptAt: now,
			}
			_, _, _ = s.Create(ctx, item, admit)
		}(i)
	}
	wg.Wait()
	items, err := s.List(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("admitted %d environments, want 3", len(items))
	}
	seen := map[int]bool{}
	for _, item := range items {
		if seen[item.RoutingPriority] {
			t.Fatalf("duplicate priority %d", item.RoutingPriority)
		}
		seen[item.RoutingPriority] = true
	}

	replay := items[0].Clone()
	replay.ID = "other"
	saved, created, err := s.Create(ctx, replay, admit)
	if err != nil || created || saved.ID != items[0].ID {
		t.Fatalf("replay = (%v, %v, %v), want existing %s", saved, created, err, items[0].ID)
	}
}
