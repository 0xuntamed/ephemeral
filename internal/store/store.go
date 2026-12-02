package store

import (
	"context"
	"errors"

	"github.com/example/ephemeral-platform/internal/environment"
)

var (
	ErrNotFound = errors.New("environment not found")
	ErrConflict = errors.New("environment update conflict")
)

type Filter struct {
	Status     environment.Status
	Repository string
	Owner      string
}

// Admit runs inside Create's critical section, after the idempotency lookup, with every
// environment that is not DESTROYED or FAILED_CLEANED. It may reject or adjust the candidate;
// concurrent creates never observe each other's partial admission.
type Admit func(active []*environment.Environment, candidate *environment.Environment) error

func isTerminal(status environment.Status) bool {
	return status == environment.StatusDestroyed || status == environment.StatusFailedCleaned
}

type Store interface {
	Create(ctx context.Context, candidate *environment.Environment, admit Admit) (saved *environment.Environment, created bool, err error)
	Get(ctx context.Context, id string) (*environment.Environment, error)
	List(ctx context.Context, filter Filter) ([]*environment.Environment, error)
	Update(ctx context.Context, id string, mutate func(*environment.Environment) error) (*environment.Environment, error)
	Close() error
}
