package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example/ephemeral-platform/internal/environment"
	"github.com/example/ephemeral-platform/internal/policy"
	"github.com/example/ephemeral-platform/internal/provider"
	"github.com/example/ephemeral-platform/internal/store"
)

func TestCreateIsIdempotentAndBecomesReady(t *testing.T) {
	service := newTestService(t)
	input := validCreateInput()
	first, created, err := service.Create(context.Background(), input)
	if err != nil {
		t.Fatalf("create first environment: %v", err)
	}
	if !created {
		t.Fatal("first request was not reported as created")
	}
	second, created, err := service.Create(context.Background(), input)
	if err != nil {
		t.Fatalf("replay create request: %v", err)
	}
	if created {
		t.Fatal("replayed request created a duplicate")
	}
	if first.ID != second.ID {
		t.Fatalf("idempotent request returned %q, want %q", second.ID, first.ID)
	}
	if err := service.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("process provisioning: %v", err)
	}
	ready, err := service.Get(context.Background(), first.ID)
	if err != nil {
		t.Fatalf("get ready environment: %v", err)
	}
	if ready.Status != environment.StatusReady {
		t.Fatalf("status = %s, want READY; last error: %s", ready.Status, ready.LastError)
	}
	if ready.PreviewURL == "" || ready.ReadyAt == nil {
		t.Fatalf("ready environment lacks preview metadata: %#v", ready)
	}
}

func TestDestroyIsAsynchronousAndIdempotent(t *testing.T) {
	service := newTestService(t)
	item, _, err := service.Create(context.Background(), validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	requested, err := service.RequestDestroy(context.Background(), item.ID, "test cleanup")
	if err != nil {
		t.Fatal(err)
	}
	if requested.DesiredState != environment.DesiredDestroyed {
		t.Fatalf("desired state = %s, want DESTROYED", requested.DesiredState)
	}
	if err := service.ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	destroyed, err := service.Get(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if destroyed.Status != environment.StatusDestroyed || destroyed.DestroyedAt == nil {
		t.Fatalf("environment was not destroyed: %#v", destroyed)
	}
	if _, err := service.RequestDestroy(context.Background(), item.ID, "duplicate cleanup"); err != nil {
		t.Fatalf("duplicate destroy request should be harmless: %v", err)
	}
}

func TestCreateAfterDestroyProvisionsFreshEnvironment(t *testing.T) {
	service := newTestService(t)
	ctx := context.Background()
	first, _, err := service.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RequestDestroy(ctx, first.ID, "TTL expired"); err != nil {
		t.Fatal(err)
	}
	if err := service.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// A CI re-run for the same commit after the preview expired must get a live
	// environment, not the destroyed record it would otherwise wait on forever.
	second, created, err := service.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatalf("create after destroy: %v", err)
	}
	if !created || second.ID == first.ID {
		t.Fatalf("create after destroy returned %s (created=%v, status %s), want a new environment", second.ID, created, second.Status)
	}
	if err := service.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	ready, err := service.Get(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ready.Status != environment.StatusReady {
		t.Fatalf("replacement status = %s, want READY", ready.Status)
	}
	old, err := service.Get(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != environment.StatusDestroyed || old.IdempotencyKey == second.IdempotencyKey {
		t.Fatalf("destroyed record should keep its status and give up its key: status %s, key %q", old.Status, old.IdempotencyKey)
	}

	replay, created, err := service.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	if created || replay.ID != second.ID {
		t.Fatalf("replay returned %s (created=%v), want idempotent replay of %s", replay.ID, created, second.ID)
	}
}

func TestCreateDuringTeardownReturnsTearingDownEnvironment(t *testing.T) {
	service := newTestService(t)
	ctx := context.Background()
	first, _, err := service.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RequestDestroy(ctx, first.ID, "pull request closed"); err != nil {
		t.Fatal(err)
	}

	// Cloud resources still exist until cleanup finishes, so the key is not released;
	// callers see desired_state DESTROYED and can fail fast.
	again, created, err := service.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	if created || again.ID != first.ID || again.DesiredState != environment.DesiredDestroyed {
		t.Fatalf("got %s (created=%v, desired %s), want the tearing-down %s", again.ID, created, again.DesiredState, first.ID)
	}
}

func TestTTLReaperSchedulesCleanup(t *testing.T) {
	service := newTestService(t)
	now := time.Date(2026, 8, 12, 8, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	input := validCreateInput()
	input.TTL = time.Hour
	item, _, err := service.Create(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if err := service.ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The first pass records desired state and the next pass performs cleanup.
	if err := service.ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	expired, err := service.Get(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if expired.Status != environment.StatusDestroyed {
		t.Fatalf("expired status = %s, want DESTROYED", expired.Status)
	}
}

func TestCapacityPolicyRejectsFourthActiveEnvironment(t *testing.T) {
	service := newTestService(t)
	for pr := 1; pr <= 3; pr++ {
		input := validCreateInput()
		input.PullRequest = pr
		input.CommitSHA = "abcdef" + string(rune('0'+pr))
		if _, _, err := service.Create(context.Background(), input); err != nil {
			t.Fatalf("create environment %d: %v", pr, err)
		}
	}
	input := validCreateInput()
	input.PullRequest = 4
	input.CommitSHA = "abcdef4"
	if _, _, err := service.Create(context.Background(), input); err == nil {
		t.Fatal("fourth active environment was accepted")
	}
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	repository, err := store.NewFileStore("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	return New(repository, provider.Demo{PreviewDomain: "preview.test", StageDelay: time.Millisecond}, Config{
		PreviewDomain: "preview.test", DefaultImage: "demo:latest",
		Policy: policy.Policy{
			DefaultTTL: 6 * time.Hour, MaxTTL: 24 * time.Hour,
			MaxCPU: 2048, MaxMemory: 4096,
			MaxEnvironmentsPerUser: 3, MaxEnvironmentsPerRepo: 10,
		},
		OperationTimeout: time.Second, WorkerConcurrency: 2,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func validCreateInput() CreateInput {
	return CreateInput{
		Repository: "acme/billing-api", Branch: "feature/checkout",
		CommitSHA: "a81f2aa", PullRequest: 127, Owner: "bilal",
		Resources: environment.Resources{CPU: 512, Memory: 1024, DatabaseMode: environment.DatabaseSharedSchema},
	}
}

func TestPreviewSchemaNameKeepsUniqueSuffix(t *testing.T) {
	long := "customer-billing-reconciliation-service-pr-1-a81f2aa"
	first, second := previewSchemaName(long+"-1ffd"), previewSchemaName(long+"-46fb")
	if first == second {
		t.Fatalf("schemas collide: %s", first)
	}
	if third := previewSchemaName(long + "x-1ffd"); third == first {
		t.Fatalf("schemas collide when IDs differ only in truncated characters: %s", first)
	}
	for _, name := range []string{first, second} {
		if len(name) > 63 || strings.Contains(name, "-") {
			t.Fatalf("invalid schema name %q", name)
		}
	}
	if got := previewSchemaName("billing-api-pr-127-a81f2aa-1ffd"); got != "preview_billing_api_pr_127_a81f2aa_1ffd" {
		t.Fatalf("short schema name = %q", got)
	}
}

func TestRoutingPriorityProbesPastLiveCollisions(t *testing.T) {
	first, err := routingPriority("acme/billing-api:1:abc", nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := routingPriority("acme/billing-api:1:abc", map[int]bool{first: true})
	if err != nil {
		t.Fatal(err)
	}
	if second == first || second < minRoutingPriority || second >= minRoutingPriority+routingPriorityRange {
		t.Fatalf("priority after collision = %d, first = %d", second, first)
	}
}

func TestConcurrentCreatesRespectCapacityAndUniquePriorities(t *testing.T) {
	service := newTestService(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for pr := 1; pr <= 12; pr++ {
		wg.Add(1)
		go func(pr int) {
			defer wg.Done()
			input := validCreateInput()
			input.PullRequest = pr
			_, _, _ = service.Create(ctx, input)
		}(pr)
	}
	wg.Wait()
	items, err := service.List(ctx, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("created %d environments, want the owner quota of 3", len(items))
	}
	seen := map[int]bool{}
	for _, item := range items {
		if seen[item.RoutingPriority] {
			t.Fatalf("duplicate routing priority %d", item.RoutingPriority)
		}
		seen[item.RoutingPriority] = true
	}
}

func TestNewCommitSupersedesOlderPreviewOnceReady(t *testing.T) {
	service := newTestService(t)
	ctx := context.Background()
	var ids []string
	for _, sha := range []string{"a81f2aa", "b92e3bb", "c03f4cc", "d14a5dd"} {
		input := validCreateInput()
		input.CommitSHA = sha
		input.IdempotencyKey = ""
		item, _, err := service.Create(ctx, input)
		if err != nil {
			t.Fatalf("create %s: %v", sha, err)
		}
		ids = append(ids, item.ID)
		if err := service.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if err := service.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range ids {
		item, err := service.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		latest := i == len(ids)-1
		if latest && item.Status != environment.StatusReady {
			t.Fatalf("latest preview status = %s", item.Status)
		}
		if !latest && item.Status != environment.StatusDestroyed {
			t.Fatalf("superseded preview %s status = %s", id, item.Status)
		}
	}
}

type flakyProvider struct {
	provider.Demo
	failures int
	calls    int
}

func (f *flakyProvider) Provision(ctx context.Context, item *environment.Environment, report provider.Reporter) (provider.ProvisionResult, error) {
	f.calls++
	if f.calls <= f.failures {
		return provider.ProvisionResult{}, fmt.Errorf("transient failure %d", f.calls)
	}
	return f.Demo.Provision(ctx, item, report)
}

func TestFailedProvisionRetriesWithBackoff(t *testing.T) {
	for _, tc := range []struct {
		failures int
		want     environment.Status
	}{{failures: 2, want: environment.StatusReady}, {failures: 3, want: environment.StatusFailed}} {
		repository, err := store.NewFileStore("")
		if err != nil {
			t.Fatal(err)
		}
		flaky := &flakyProvider{Demo: provider.Demo{PreviewDomain: "preview.test"}, failures: tc.failures}
		service := New(repository, flaky, Config{
			PreviewDomain: "preview.test", DefaultImage: "demo:latest",
			Policy:           policy.Policy{DefaultTTL: time.Hour, MaxTTL: time.Hour, MaxCPU: 2048, MaxMemory: 4096, MaxEnvironmentsPerUser: 3, MaxEnvironmentsPerRepo: 3},
			OperationTimeout: time.Second, WorkerConcurrency: 1, MaxProvisionAttempts: 3,
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		clock := time.Now()
		service.now = func() time.Time { return clock }
		ctx := context.Background()
		item, _, err := service.Create(ctx, validCreateInput())
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5; i++ {
			if err := service.ProcessOnce(ctx); err != nil {
				t.Fatal(err)
			}
			clock = clock.Add(time.Minute)
		}
		got, err := service.Get(ctx, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != tc.want || flaky.calls != min(tc.failures+1, 3) {
			t.Fatalf("failures=%d: status %s after %d calls", tc.failures, got.Status, flaky.calls)
		}
		_ = repository.Close()
	}
}

func TestDestroyedReplacementDoesNotSupersedeOlderPreview(t *testing.T) {
	service := newTestService(t)
	ctx := context.Background()
	old, _, err := service.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	input := validCreateInput()
	input.CommitSHA = "b92e3bb"
	replacement, _, err := service.Create(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RequestDestroy(ctx, replacement.ID, "cancelled"); err != nil {
		t.Fatal(err)
	}
	ready, err := service.Get(ctx, replacement.ID)
	if err != nil {
		t.Fatal(err)
	}
	service.supersedeOlder(ctx, ready)
	if got, _ := service.Get(ctx, old.ID); got.DesiredState != environment.DesiredReady {
		t.Fatalf("older preview desired state = %s", got.DesiredState)
	}
}

func TestFailedPreviewsOfSamePullRequestCountTowardQuota(t *testing.T) {
	service := newTestService(t)
	ctx := context.Background()
	for i, sha := range []string{"a81f2aa", "b92e3bb", "c03f4cc"} {
		input := validCreateInput()
		input.CommitSHA = sha
		item, _, err := service.Create(ctx, input)
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		if _, err := service.store.Update(ctx, item.ID, func(item *environment.Environment) error {
			return item.SetStatus(environment.StatusFailed, "simulated failure", time.Now())
		}); err != nil {
			t.Fatal(err)
		}
	}
	input := validCreateInput()
	input.CommitSHA = "d14a5dd"
	if _, _, err := service.Create(ctx, input); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("create past quota error = %v", err)
	}
}

func TestKeepPreviousLeavesOlderPreviewRunning(t *testing.T) {
	service := newTestService(t)
	ctx := context.Background()
	current, _, err := service.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	input := validCreateInput()
	input.CommitSHA = "b92e3bb"
	input.KeepPrevious = true
	rebuild, _, err := service.Create(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := service.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{current.ID, rebuild.ID} {
		if item, _ := service.Get(ctx, id); item.Status != environment.StatusReady || item.DesiredState != environment.DesiredReady {
			t.Fatalf("preview %s status = %s desired = %s", id, item.Status, item.DesiredState)
		}
	}
}
