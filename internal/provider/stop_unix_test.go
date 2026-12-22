//go:build unix

package provider

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/example/ephemeral-platform/internal/environment"
)

func TestCancelledTerraformIsInterruptedNotKilled(t *testing.T) {
	tf, log := fakeTerraform(t, "", "")
	t.Setenv("FAKE_TERRAFORM_HANG", "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tf.Provision(ctx, testItem(), func(environment.Status, string) error { return nil })
		done <- err
	}()

	pid := 0
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("apply never started")
		}
		calls, _ := os.ReadFile(log)
		if _, line, found := strings.Cut(string(calls), "applying as pid "); found && strings.HasSuffix(line, "\n") {
			fmt.Sscan(line, &pid)
		}
	}
	// A terminal sends Ctrl-C to the whole foreground group. Terraform must not be in it: a
	// second interrupt makes it exit at once without releasing the lock.
	if group, err := syscall.Getpgid(pid); err != nil || group != pid {
		t.Errorf("terraform process group = %d (%v), want its own group %d", group, err, pid)
	}
	cancel()
	if err := <-done; err == nil {
		t.Error("cancelled apply reported success")
	}
	if calls, _ := os.ReadFile(log); !strings.Contains(string(calls), "interrupted") {
		t.Errorf("terraform was killed without a chance to release its state lock:\n%s", calls)
	}
}
