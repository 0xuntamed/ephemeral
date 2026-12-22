package controlplane

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/example/ephemeral-platform/internal/environment"
	"github.com/example/ephemeral-platform/internal/policy"
	"github.com/example/ephemeral-platform/internal/provider"
	"github.com/example/ephemeral-platform/internal/store"
)

var (
	ErrInvalidInput   = errors.New("invalid input")
	ErrInvalidState   = errors.New("invalid environment state")
	errNotCandidate   = errors.New("not a lifecycle candidate")
	errDestroyWanted  = errors.New("destruction requested during provisioning")
	repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	commitPattern     = regexp.MustCompile(`^[A-Fa-f0-9]{7,64}$`)
)

type Config struct {
	PreviewDomain     string
	DefaultImage      string
	Policy            policy.Policy
	OperationTimeout  time.Duration
	WorkerConcurrency int
	// MaxProvisionAttempts bounds automatic provisioning retries; values below 1 mean 1.
	MaxProvisionAttempts int
}

type CreateInput struct {
	Repository     string
	Branch         string
	CommitSHA      string
	PullRequest    int
	Owner          string
	Image          string
	TTL            time.Duration
	Resources      environment.Resources
	IdempotencyKey string
	// KeepPrevious leaves earlier previews of the pull request running, e.g. when
	// rebuilding a commit that is no longer the pull request head.
	KeepPrevious bool
}

type Counters struct {
	created            atomic.Uint64
	idempotentHits     atomic.Uint64
	provisionSucceeded atomic.Uint64
	provisionFailed    atomic.Uint64
	destroySucceeded   atomic.Uint64
	destroyFailed      atomic.Uint64
}

type Service struct {
	store     store.Store
	provider  provider.Provider
	config    Config
	logger    *slog.Logger
	now       func() time.Time
	wake      chan struct{}
	processMu sync.Mutex
	slots     chan struct{}
	opsMu     sync.Mutex
	ops       map[string]struct{}
	opsWG     sync.WaitGroup
	counters  Counters
}

func New(repository store.Store, infrastructure provider.Provider, cfg Config, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.WorkerConcurrency < 1 {
		cfg.WorkerConcurrency = 1
	}
	if cfg.MaxProvisionAttempts < 1 {
		cfg.MaxProvisionAttempts = 1
	}
	return &Service{
		store: repository, provider: infrastructure, config: cfg, logger: logger,
		now: time.Now, wake: make(chan struct{}, 1),
		slots: make(chan struct{}, cfg.WorkerConcurrency), ops: make(map[string]struct{}),
	}
}

func (s *Service) Create(ctx context.Context, input CreateInput) (*environment.Environment, bool, error) {
	input.Repository = strings.TrimSpace(input.Repository)
	input.Branch = strings.TrimSpace(input.Branch)
	input.CommitSHA = strings.ToLower(strings.TrimSpace(input.CommitSHA))
	input.Owner = strings.TrimSpace(input.Owner)
	input.Image = strings.TrimSpace(input.Image)
	input.IdempotencyKey = strings.TrimSpace(input.IdempotencyKey)
	if !repositoryPattern.MatchString(input.Repository) {
		return nil, false, fmt.Errorf("%w: repository must use owner/name format", ErrInvalidInput)
	}
	if input.Branch == "" || len(input.Branch) > 200 {
		return nil, false, fmt.Errorf("%w: branch is required and must be at most 200 characters", ErrInvalidInput)
	}
	if !commitPattern.MatchString(input.CommitSHA) {
		return nil, false, fmt.Errorf("%w: commit_sha must be a 7-64 character hexadecimal SHA", ErrInvalidInput)
	}
	if input.PullRequest <= 0 {
		return nil, false, fmt.Errorf("%w: pull_request must be positive", ErrInvalidInput)
	}
	if input.Owner == "" {
		return nil, false, fmt.Errorf("%w: owner is required", ErrInvalidInput)
	}
	if input.Image == "" {
		input.Image = s.config.DefaultImage
	}
	if input.TTL == 0 {
		input.TTL = s.config.Policy.DefaultTTL
	}
	if input.Resources.CPU == 0 {
		input.Resources.CPU = cmp.Or(s.config.Policy.DefaultCPU, 512)
	}
	if input.Resources.Memory == 0 {
		input.Resources.Memory = cmp.Or(s.config.Policy.DefaultMemory, 1024)
	}
	if input.Resources.DatabaseMode == "" {
		input.Resources.DatabaseMode = cmp.Or(s.config.Policy.DefaultDatabaseMode, environment.DatabaseSharedSchema)
	}
	if err := s.config.Policy.ValidateRequest(input.TTL, input.Resources); err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if input.IdempotencyKey == "" {
		input.IdempotencyKey = fmt.Sprintf("%s:%d:%s", strings.ToLower(input.Repository), input.PullRequest, input.CommitSHA)
	}
	// The idempotency lookup belongs before capacity enforcement: a duplicate webhook
	// must return its original environment even when the owner is already at quota.
	existing, err := s.store.List(ctx, store.Filter{})
	if err != nil {
		return nil, false, err
	}
	for _, item := range existing {
		if item.IdempotencyKey != input.IdempotencyKey {
			continue
		}
		if item.Status != environment.StatusDestroyed && item.Status != environment.StatusFailedCleaned {
			s.counters.idempotentHits.Add(1)
			return item, false, nil
		}
		// The environment and its cloud resources are gone, so replaying it would hand the
		// caller a dead preview. Release the key and provision a fresh one instead.
		if err := s.releaseIdempotencyKey(ctx, item.ID, input.IdempotencyKey); err != nil {
			return nil, false, err
		}
	}
	now := s.now().UTC()
	id, err := environmentID(input.Repository, input.PullRequest, input.CommitSHA)
	if err != nil {
		return nil, false, err
	}
	databaseSchema := ""
	if input.Resources.DatabaseMode == environment.DatabaseSharedSchema {
		databaseSchema = previewSchemaName(id)
	}
	item := &environment.Environment{
		ID: id, IdempotencyKey: input.IdempotencyKey, Repository: input.Repository,
		Branch: input.Branch, CommitSHA: input.CommitSHA, PullRequest: input.PullRequest,
		KeepPrevious: input.KeepPrevious, Owner: input.Owner, Image: input.Image, Status: environment.StatusRequested,
		DesiredState: environment.DesiredReady, StatusMessage: "Environment request accepted",
		TerraformWorkspace: id, DatabaseSchema: databaseSchema,
		Resources:           input.Resources,
		CloudResources:      make([]environment.CloudResource, 0),
		EstimatedHourlyCost: estimateHourlyCost(input.Resources), CreatedAt: now,
		UpdatedAt: now, ExpiresAt: now.Add(input.TTL), NextAttemptAt: now,
	}
	item.AddEvent(item.Status, item.StatusMessage, now)
	saved, created, err := s.store.Create(ctx, item, s.admit)
	if err != nil {
		return nil, false, err
	}
	if created {
		s.counters.created.Add(1)
		s.signalWorker()
	} else {
		s.counters.idempotentHits.Add(1)
	}
	return saved, created, nil
}

// releaseIdempotencyKey renames a terminal environment's key so a new request can claim it.
// Concurrent callers are safe: only the first rename applies, and the store's unique key
// lets exactly one of the creates that follow win while the rest replay the winner.
func (s *Service) releaseIdempotencyKey(ctx context.Context, id, key string) error {
	now := s.now().UTC()
	_, err := s.store.Update(ctx, id, func(item *environment.Environment) error {
		if item.IdempotencyKey != key {
			return errNotCandidate
		}
		item.IdempotencyKey = key + "#released:" + item.ID
		item.UpdatedAt = now
		item.AddEvent(item.Status, "Idempotency key released to a new environment request", now)
		return nil
	})
	if errors.Is(err, errNotCandidate) {
		return nil
	}
	return err
}

func (s *Service) Get(ctx context.Context, id string) (*environment.Environment, error) {
	return s.store.Get(ctx, id)
}

func (s *Service) List(ctx context.Context, filter store.Filter) ([]*environment.Environment, error) {
	return s.store.List(ctx, filter)
}

func (s *Service) RequestDestroy(ctx context.Context, id, reason string) (*environment.Environment, error) {
	now := s.now().UTC()
	item, err := s.store.Update(ctx, id, func(item *environment.Environment) error {
		if item.Status == environment.StatusDestroyed || item.Status == environment.StatusFailedCleaned {
			return nil
		}
		item.DesiredState = environment.DesiredDestroyed
		item.NextAttemptAt = now
		item.UpdatedAt = now
		if strings.TrimSpace(reason) == "" {
			reason = "Destruction requested"
		}
		item.AddEvent(item.Status, reason, now)
		return nil
	})
	if err == nil {
		s.signalWorker()
	}
	return item, err
}

func (s *Service) Extend(ctx context.Context, id string, extension time.Duration) (*environment.Environment, error) {
	if extension <= 0 {
		return nil, fmt.Errorf("%w: extension must be positive", ErrInvalidInput)
	}
	now := s.now().UTC()
	return s.store.Update(ctx, id, func(item *environment.Environment) error {
		if item.DesiredState != environment.DesiredReady || item.Status == environment.StatusDestroyed {
			return fmt.Errorf("%w: only active environments can be extended", ErrInvalidState)
		}
		maximum := item.CreatedAt.Add(s.config.Policy.MaxTTL)
		candidate := item.ExpiresAt.Add(extension)
		if candidate.After(maximum) {
			return fmt.Errorf("%w: extension exceeds the absolute maximum lifetime of %s", ErrInvalidInput, s.config.Policy.MaxTTL)
		}
		item.ExpiresAt = candidate
		item.UpdatedAt = now
		item.AddEvent(item.Status, "TTL extended by "+extension.String(), now)
		return nil
	})
}

func (s *Service) Retry(ctx context.Context, id string) (*environment.Environment, error) {
	now := s.now().UTC()
	item, err := s.store.Update(ctx, id, func(item *environment.Environment) error {
		switch item.Status {
		case environment.StatusFailed:
			if err := item.SetStatus(environment.StatusRequested, "Provisioning retry requested", now); err != nil {
				return err
			}
			item.DesiredState = environment.DesiredReady
		case environment.StatusDestroyFailed, environment.StatusOrphaned:
			item.DesiredState = environment.DesiredDestroyed
			item.NextAttemptAt = now
			item.UpdatedAt = now
			item.AddEvent(item.Status, "Cleanup retry requested", now)
		default:
			return fmt.Errorf("%w: status %s cannot be retried", ErrInvalidState, item.Status)
		}
		item.LastError = ""
		item.NextAttemptAt = now
		return nil
	})
	if err == nil {
		s.signalWorker()
	}
	return item, err
}

func (s *Service) RunWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.logger.Info("lifecycle worker started", "provider", s.provider.Name(), "interval", interval)
	defer s.opsWG.Wait()
	for {
		if err := s.reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Error("lifecycle reconciliation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

func (s *Service) TriggerReconcile() {
	s.signalWorker()
}

// ProcessOnce runs one reconciliation pass and waits for the operations it started.
func (s *Service) ProcessOnce(ctx context.Context) error {
	if err := s.reconcile(ctx); err != nil {
		return err
	}
	s.opsWG.Wait()
	return ctx.Err()
}

// reconcile schedules cleanup and starts lifecycle operations without waiting for them, so
// one slow Terraform run cannot delay TTL reaping or other environments.
func (s *Service) reconcile(ctx context.Context) error {
	if !s.processMu.TryLock() {
		return nil
	}
	defer s.processMu.Unlock()
	items, err := s.store.List(ctx, store.Filter{})
	if err != nil {
		return err
	}
	now := s.now().UTC()
	// The lease must outlast an operation that is still stopping, or another worker process
	// would start cleanup next to it.
	lease := s.config.OperationTimeout + provider.StopGracePeriod
	for _, item := range items {
		if item.DesiredState == environment.DesiredReady && item.Status != environment.StatusDestroyed && !item.ExpiresAt.After(now) {
			if _, err := s.RequestDestroy(ctx, item.ID, "TTL expired; cleanup scheduled by reconciler"); err != nil {
				s.logger.Error("schedule expired environment cleanup", "environment_id", item.ID, "error", err)
			}
			continue
		}
		if isInFlight(item.Status) && now.Sub(item.UpdatedAt) > lease && !s.isRunning(item.ID) {
			_, err := s.store.Update(ctx, item.ID, func(current *environment.Environment) error {
				if !isInFlight(current.Status) || now.Sub(current.UpdatedAt) <= lease {
					return errNotCandidate
				}
				if err := current.SetStatus(environment.StatusOrphaned, "Operation lease expired; cleanup scheduled", now); err != nil {
					return err
				}
				current.DesiredState = environment.DesiredDestroyed
				current.NextAttemptAt = now
				return nil
			})
			if err != nil && !errors.Is(err, errNotCandidate) {
				s.logger.Error("mark stale environment orphaned", "environment_id", item.ID, "error", err)
			}
		}
	}
	items, err = s.store.List(ctx, store.Filter{})
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.NextAttemptAt.After(now) {
			continue
		}
		shouldProvision := item.DesiredState == environment.DesiredReady && item.Status == environment.StatusRequested
		shouldDestroy := item.DesiredState == environment.DesiredDestroyed && item.Status != environment.StatusDestroyed && item.Status != environment.StatusDestroying && item.Status != environment.StatusFailedCleaned && !isProvisioning(item.Status)
		switch {
		case shouldProvision:
			s.startOperation(ctx, item.ID, s.processProvision)
		case shouldDestroy:
			s.startOperation(ctx, item.ID, s.processDestroy)
		}
	}
	return ctx.Err()
}

func (s *Service) isRunning(id string) bool {
	s.opsMu.Lock()
	defer s.opsMu.Unlock()
	_, running := s.ops[id]
	return running
}

// startOperation runs at most one operation per environment in this process, bounded by
// WorkerConcurrency. Completion wakes the worker so follow-up work starts promptly.
func (s *Service) startOperation(ctx context.Context, id string, run func(context.Context, string) error) {
	s.opsMu.Lock()
	if _, running := s.ops[id]; running {
		s.opsMu.Unlock()
		return
	}
	s.ops[id] = struct{}{}
	s.opsMu.Unlock()
	s.opsWG.Add(1)
	go func() {
		defer s.opsWG.Done()
		defer func() {
			s.opsMu.Lock()
			delete(s.ops, id)
			s.opsMu.Unlock()
			s.signalWorker()
		}()
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-ctx.Done():
			return
		}
		if err := run(ctx, id); err != nil && !errors.Is(err, errNotCandidate) && !errors.Is(err, context.Canceled) {
			s.logger.Error("environment operation failed", "environment_id", id, "error", err)
		}
	}()
}

func (s *Service) processProvision(parent context.Context, id string) error {
	now := s.now().UTC()
	claimed, err := s.store.Update(parent, id, func(item *environment.Environment) error {
		if item.Status != environment.StatusRequested || item.DesiredState != environment.DesiredReady || item.NextAttemptAt.After(now) {
			return errNotCandidate
		}
		if err := item.SetStatus(environment.StatusPlanning, "Validating policy and preparing Terraform state", now); err != nil {
			return err
		}
		item.ProvisionAttempts++
		return nil
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, s.config.OperationTimeout)
	defer cancel()
	started := time.Now()
	reporter := func(status environment.Status, message string) error {
		_, err := s.store.Update(ctx, id, func(item *environment.Environment) error {
			if item.DesiredState == environment.DesiredDestroyed {
				return errDestroyWanted
			}
			return item.SetStatus(status, message, s.now().UTC())
		})
		return err
	}
	result, err := s.provider.Provision(ctx, claimed, reporter)
	if errors.Is(err, errDestroyWanted) {
		_, updateErr := s.store.Update(parent, id, func(item *environment.Environment) error {
			return item.SetStatus(environment.StatusFailed, "Provisioning stopped because destruction was requested", s.now().UTC())
		})
		return updateErr
	}
	if err != nil {
		s.counters.provisionFailed.Add(1)
		_, updateErr := s.store.Update(parent, id, func(item *environment.Environment) error {
			now := s.now().UTC()
			if transitionErr := item.SetStatus(environment.StatusFailed, "Provisioning failed", now); transitionErr != nil {
				return transitionErr
			}
			item.LastError = truncate(err.Error(), 4000)
			if item.DesiredState != environment.DesiredReady || item.ProvisionAttempts >= s.config.MaxProvisionAttempts {
				return nil
			}
			// Terraform apply is idempotent against the same workspace, so a retry resumes from
			// whatever the failed attempt created.
			backoff := retryBackoff(item.ProvisionAttempts)
			item.NextAttemptAt = now.Add(backoff)
			return item.SetStatus(environment.StatusRequested, fmt.Sprintf("Retrying provisioning in %s (attempt %d of %d)", backoff, item.ProvisionAttempts+1, s.config.MaxProvisionAttempts), now)
		})
		if updateErr != nil {
			return errors.Join(err, updateErr)
		}
		return err
	}
	ready, err := s.store.Update(parent, id, func(item *environment.Environment) error {
		now := s.now().UTC()
		if err := item.SetStatus(environment.StatusReady, "Preview environment is ready", now); err != nil {
			return err
		}
		item.PreviewURL = result.PreviewURL
		item.CloudResources = result.CloudResources
		item.ReadyAt = &now
		item.LastHeartbeat = &now
		item.LastError = ""
		return nil
	})
	if err == nil {
		s.counters.provisionSucceeded.Add(1)
		s.logger.Info("environment ready", "environment_id", id, "duration", time.Since(started))
		s.supersedeOlder(parent, ready)
	}
	return err
}

// supersedeOlder retires previews of earlier commits on the same pull request once the
// newer one is ready, so reviewers keep a working preview while the replacement rolls out.
func (s *Service) supersedeOlder(ctx context.Context, ready *environment.Environment) {
	if ready.DesiredState != environment.DesiredReady || ready.KeepPrevious {
		return
	}
	items, err := s.store.List(ctx, store.Filter{Repository: ready.Repository})
	if err != nil {
		s.logger.Error("list superseded environments", "environment_id", ready.ID, "error", err)
		return
	}
	for _, item := range items {
		if !samePullRequest(item, ready) || item.ID == ready.ID || item.DesiredState != environment.DesiredReady || !item.CreatedAt.Before(ready.CreatedAt) {
			continue
		}
		if _, err := s.RequestDestroy(ctx, item.ID, "Superseded by "+ready.ID); err != nil {
			s.logger.Error("destroy superseded environment", "environment_id", item.ID, "error", err)
		}
	}
}

func samePullRequest(a, b *environment.Environment) bool {
	return a.PullRequest > 0 && a.PullRequest == b.PullRequest && a.Repository == b.Repository
}

func (s *Service) processDestroy(parent context.Context, id string) error {
	now := s.now().UTC()
	claimed, err := s.store.Update(parent, id, func(item *environment.Environment) error {
		if item.DesiredState != environment.DesiredDestroyed || item.Status == environment.StatusDestroyed || item.Status == environment.StatusDestroying || isProvisioning(item.Status) || item.NextAttemptAt.After(now) {
			return errNotCandidate
		}
		if err := item.SetStatus(environment.StatusDestroying, "Destroying cloud resources and isolated data", now); err != nil {
			return err
		}
		item.DestroyAttempts++
		return nil
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, s.config.OperationTimeout)
	defer cancel()
	if err := s.provider.Destroy(ctx, claimed, func(status environment.Status, message string) error { return nil }); err != nil {
		s.counters.destroyFailed.Add(1)
		_, updateErr := s.store.Update(parent, id, func(item *environment.Environment) error {
			now := s.now().UTC()
			if transitionErr := item.SetStatus(environment.StatusDestroyFailed, "Cleanup failed and will be retried", now); transitionErr != nil {
				return transitionErr
			}
			item.LastError = truncate(err.Error(), 4000)
			item.NextAttemptAt = now.Add(retryBackoff(item.DestroyAttempts))
			return nil
		})
		if updateErr != nil {
			return errors.Join(err, updateErr)
		}
		return err
	}
	_, err = s.store.Update(parent, id, func(item *environment.Environment) error {
		now := s.now().UTC()
		if err := item.SetStatus(environment.StatusDestroyed, "Environment and associated resources destroyed", now); err != nil {
			return err
		}
		item.DestroyedAt = &now
		item.LastError = ""
		return nil
	})
	if err == nil {
		s.counters.destroySucceeded.Add(1)
	}
	return err
}

func (s *Service) signalWorker() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) Metrics(ctx context.Context) (string, error) {
	items, err := s.store.List(ctx, store.Filter{})
	if err != nil {
		return "", err
	}
	counts := make(map[environment.Status]int)
	active := 0
	estimatedCost := 0.0
	for _, item := range items {
		counts[item.Status]++
		if item.Status != environment.StatusDestroyed && item.Status != environment.StatusFailedCleaned {
			active++
			estimatedCost += item.EstimatedHourlyCost
		}
	}
	statuses := make([]string, 0, len(counts))
	for status := range counts {
		statuses = append(statuses, string(status))
	}
	sort.Strings(statuses)
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP ephemeral_environments_active Current non-destroyed environments.\n# TYPE ephemeral_environments_active gauge\nephemeral_environments_active %d\n", active)
	fmt.Fprintf(&b, "# HELP ephemeral_environment_estimated_hourly_cost Estimated hourly cost of active environments.\n# TYPE ephemeral_environment_estimated_hourly_cost gauge\nephemeral_environment_estimated_hourly_cost %.4f\n", estimatedCost)
	for _, status := range statuses {
		fmt.Fprintf(&b, "ephemeral_environments_status{status=%q} %d\n", status, counts[environment.Status(status)])
	}
	fmt.Fprintf(&b, "ephemeral_environments_created_total %d\n", s.counters.created.Load())
	fmt.Fprintf(&b, "ephemeral_idempotent_requests_total %d\n", s.counters.idempotentHits.Load())
	fmt.Fprintf(&b, "ephemeral_provision_succeeded_total %d\n", s.counters.provisionSucceeded.Load())
	fmt.Fprintf(&b, "ephemeral_provision_failed_total %d\n", s.counters.provisionFailed.Load())
	fmt.Fprintf(&b, "ephemeral_destroy_succeeded_total %d\n", s.counters.destroySucceeded.Load())
	fmt.Fprintf(&b, "ephemeral_destroy_failed_total %d\n", s.counters.destroyFailed.Load())
	return b.String(), nil
}

func environmentID(repository string, pullRequest int, commitSHA string) (string, error) {
	repoName := repository[strings.LastIndex(repository, "/")+1:]
	repoName = sanitizeSlug(repoName)
	sha := commitSHA
	if len(sha) > 7 {
		sha = sha[:7]
	}
	base := fmt.Sprintf("%s-pr-%d-%s", repoName, pullRequest, sha)
	if len(base) > 56 {
		base = base[:56]
	}
	random := make([]byte, 2)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate environment id: %w", err)
	}
	return strings.Trim(base, "-") + "-" + hex.EncodeToString(random), nil
}

// previewSchemaName fits PostgreSQL's 63-byte identifier limit; truncated names end in a
// hash of the full ID so environments that share a long prefix cannot share a schema.
func previewSchemaName(id string) string {
	name := strings.ReplaceAll("preview_"+id, "-", "_")
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "_" + hex.EncodeToString(sum[:])[:12]
	return strings.TrimRight(name[:63-len(suffix)], "_") + suffix
}

func sanitizeSlug(value string) string {
	value = strings.ToLower(value)
	var b strings.Builder
	lastDash := false
	for _, character := range value {
		valid := character >= 'a' && character <= 'z' || character >= '0' && character <= '9'
		if valid {
			b.WriteRune(character)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// admit enforces capacity and assigns a listener priority that no live environment holds;
// the store runs it atomically with the insert.
func (s *Service) admit(active []*environment.Environment, candidate *environment.Environment) error {
	// A ready preview of the same pull request is retired once the candidate is ready, so it
	// does not count against the quota that would otherwise block every new commit. Failed or
	// in-flight previews still count, so failing commits cannot pile up outside the quota.
	counted := make([]*environment.Environment, 0, len(active))
	for _, item := range active {
		if candidate.KeepPrevious || !samePullRequest(item, candidate) || item.Status != environment.StatusReady {
			counted = append(counted, item)
		}
	}
	if err := s.config.Policy.ValidateCapacity(counted, candidate.Owner, candidate.Repository); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	used := make(map[int]bool, len(active))
	for _, item := range active {
		used[item.RoutingPriority] = true
	}
	priority, err := routingPriority(candidate.IdempotencyKey, used)
	if err != nil {
		return err
	}
	candidate.RoutingPriority = priority
	return nil
}

const (
	minRoutingPriority   = 1000
	routingPriorityRange = 48000
)

func routingPriority(key string, used map[int]bool) (int, error) {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(key))
	start := int(hash.Sum32() % routingPriorityRange)
	for offset := 0; offset < routingPriorityRange; offset++ {
		priority := minRoutingPriority + (start+offset)%routingPriorityRange
		if !used[priority] {
			return priority, nil
		}
	}
	return 0, fmt.Errorf("%w: no free listener rule priority", ErrInvalidInput)
}

func estimateHourlyCost(resources environment.Resources) float64 {
	// Deliberately labeled as an estimate: tune these coefficients for the target AWS region.
	compute := (float64(resources.CPU) / 1024) * 0.04048
	memory := (float64(resources.Memory) / 1024) * 0.004445
	return compute + memory
}

func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 6 {
		attempt = 6
	}
	return time.Duration(1<<attempt) * time.Second
}

func isInFlight(status environment.Status) bool {
	return isProvisioning(status) || status == environment.StatusDestroying
}

// isProvisioning reports whether a provision operation owns the environment. Destroy waits
// for it to stop, because a concurrent destroy could finish before apply creates resources.
func isProvisioning(status environment.Status) bool {
	return status == environment.StatusPlanning || status == environment.StatusProvisioning || status == environment.StatusHealthCheck
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
