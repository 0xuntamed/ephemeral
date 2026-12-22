package controlplane

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/example/ephemeral-platform/internal/environment"
	"github.com/example/ephemeral-platform/internal/policy"
	"github.com/example/ephemeral-platform/internal/provider"
	"github.com/example/ephemeral-platform/internal/store"
)

// gatedProvider blocks provisioning of the slow repository until release is closed.
type gatedProvider struct {
	release chan struct{}
	mu      sync.Mutex
	calls   []string
}

func (g *gatedProvider) Name() string { return "gated" }

func (g *gatedProvider) record(call string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, call)
}

func (g *gatedProvider) Provision(ctx context.Context, item *environment.Environment, report provider.Reporter) (provider.ProvisionResult, error) {
	g.record("provision-start:" + item.Repository)
	if item.Repository == "acme/slow" {
		select {
		case <-g.release:
		case <-ctx.Done():
			return provider.ProvisionResult{}, ctx.Err()
		}
	}
	for _, status := range []environment.Status{environment.StatusProvisioning, environment.StatusHealthCheck} {
		if err := report(status, "stage"); err != nil {
			g.record("provision-aborted:" + item.Repository)
			return provider.ProvisionResult{}, err
		}
	}
	g.record("provision-done:" + item.Repository)
	return provider.ProvisionResult{PreviewURL: "https://" + item.ID + ".preview.test"}, nil
}

func (g *gatedProvider) Destroy(_ context.Context, item *environment.Environment, _ provider.Reporter) error {
	g.record("destroy:" + item.Repository)
	return nil
}

func newGatedService(t *testing.T) (*Service, *gatedProvider) {
	t.Helper()
	repository, err := store.NewFileStore("")
	if err != nil {
		t.Fatal(err)
	}
	gate := &gatedProvider{release: make(chan struct{})}
	return New(repository, gate, Config{
		PreviewDomain: "preview.test", DefaultImage: "demo:latest",
		Policy: policy.Policy{
			DefaultTTL: 6 * time.Hour, MaxTTL: 24 * time.Hour, MaxCPU: 2048, MaxMemory: 4096,
			MaxEnvironmentsPerUser: 10, MaxEnvironmentsPerRepo: 10,
		},
		OperationTimeout: time.Minute, WorkerConcurrency: 4,
	}, slog.New(slog.NewTextHandler(io.Discard, nil))), gate
}

func waitForStatus(t *testing.T, s *Service, id string, want environment.Status) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		item, err := s.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if item.Status == want {
			return
		}
		_ = s.reconcile(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
	item, _ := s.Get(context.Background(), id)
	t.Fatalf("%s status = %s, want %s", id, item.Status, want)
}

func TestSlowOperationDoesNotBlockOtherEnvironments(t *testing.T) {
	ctx := context.Background()
	s, gate := newGatedService(t)
	slowInput := validCreateInput()
	slowInput.Repository = "acme/slow"
	slow, _, err := s.Create(ctx, slowInput)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	fast, _, err := s.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, fast.ID, environment.StatusReady)

	close(gate.release)
	if err := s.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, slow.ID, environment.StatusReady)
}

func TestDestroyWaitsForInFlightProvision(t *testing.T) {
	ctx := context.Background()
	s, gate := newGatedService(t)
	input := validCreateInput()
	input.Repository = "acme/slow"
	item, _, err := s.Create(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, item.ID, environment.StatusPlanning)
	if _, err := s.RequestDestroy(ctx, item.ID, "pull request closed"); err != nil {
		t.Fatal(err)
	}
	// Destroy must not start while apply may still be creating resources.
	if err := s.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	if err := s.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, item.ID, environment.StatusDestroyed)

	gate.mu.Lock()
	defer gate.mu.Unlock()
	want := []string{"provision-start:acme/slow", "provision-aborted:acme/slow", "destroy:acme/slow"}
	if len(gate.calls) != len(want) {
		t.Fatalf("calls = %v, want %v", gate.calls, want)
	}
	for i := range want {
		if gate.calls[i] != want[i] {
			t.Fatalf("calls = %v, want %v", gate.calls, want)
		}
	}
}

func TestLeaseOutlastsAnOperationThatIsStillStopping(t *testing.T) {
	ctx := context.Background()
	s, _ := newGatedService(t)
	item, _, err := s.Create(ctx, validCreateInput())
	if err != nil {
		t.Fatal(err)
	}
	claimed := time.Now().UTC()
	// Another worker process owns the operation, so this service is not running it.
	if _, err := s.store.Update(ctx, item.ID, func(e *environment.Environment) error {
		return e.SetStatus(environment.StatusPlanning, "claimed elsewhere", claimed)
	}); err != nil {
		t.Fatal(err)
	}
	lease := s.config.OperationTimeout + provider.StopGracePeriod
	for _, check := range []struct {
		age      time.Duration
		orphaned bool
	}{{lease - time.Second, false}, {lease + time.Second, true}} {
		s.now = func() time.Time { return claimed.Add(check.age) }
		if err := s.ProcessOnce(ctx); err != nil {
			t.Fatal(err)
		}
		current, err := s.Get(ctx, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if orphaned := current.Status != environment.StatusPlanning; orphaned != check.orphaned {
			t.Errorf("after %s: status = %s, want orphaned = %v", check.age, current.Status, check.orphaned)
		}
	}
}
