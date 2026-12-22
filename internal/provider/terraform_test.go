package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/example/ephemeral-platform/internal/environment"
)

// TestMain lets the test binary stand in for Terraform, so the tests need no shell and run on
// every platform.
func TestMain(m *testing.M) {
	if log := os.Getenv("FAKE_TERRAFORM_LOG"); log != "" {
		os.Exit(runFakeTerraform(log, os.Args[2:])) // os.Args[1] is -chdir
	}
	os.Exit(m.Run())
}

// runFakeTerraform logs its arguments and answers `output -json` and `workspace list` the way
// Terraform does, including stderr noise. With FAKE_TERRAFORM_HANG set, apply runs until it is
// interrupted.
func runFakeTerraform(log string, args []string) int {
	record := func(line string) {
		file, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		defer file.Close()
		fmt.Fprintln(file, line)
	}
	command := strings.Join(args, " ")
	record(command)
	fmt.Fprintln(os.Stderr, "Warning: provider deprecation")
	switch {
	case command == "output -json":
		fmt.Printf(`{"preview_url":{"value":%q},"ecs_service_arn":{"value":"arn:ecs"}}`, os.Getenv("FAKE_TERRAFORM_PREVIEW_URL"))
	case command == "workspace list":
		fmt.Print(os.Getenv("FAKE_TERRAFORM_WORKSPACES"))
	case args[0] == "apply" && os.Getenv("FAKE_TERRAFORM_HANG") != "":
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		record(fmt.Sprintf("applying as pid %d", os.Getpid()))
		select {
		case <-interrupts:
			record("interrupted")
		case <-time.After(20 * time.Second):
			record("never stopped")
		}
		return 1
	}
	return 0
}

func fakeTerraform(t *testing.T, previewURL, workspaces string) (Terraform, string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	t.Setenv("FAKE_TERRAFORM_LOG", log)
	t.Setenv("FAKE_TERRAFORM_PREVIEW_URL", previewURL)
	t.Setenv("FAKE_TERRAFORM_WORKSPACES", workspaces)
	return Terraform{Binary: binary, Directory: dir, DataDirectory: filepath.Join(dir, "data"), PreviewDomain: "preview.test"}, log
}

func testItem() *environment.Environment {
	return &environment.Environment{ID: "billing-api-pr-1-abc-1234", TerraformWorkspace: "billing-api-pr-1-abc-1234", Image: "demo:latest", Resources: environment.Resources{CPU: 256, Memory: 512}}
}

func TestTerraformOutputIgnoresStderr(t *testing.T) {
	preview := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {}))
	defer preview.Close()
	tf, _ := fakeTerraform(t, preview.URL, "")
	result, err := tf.Provision(context.Background(), testItem(), func(environment.Status, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.PreviewURL != preview.URL || len(result.CloudResources) != 1 {
		t.Fatalf("result = %+v", result)
	}
}

func TestTerraformDestroySkipsMissingWorkspace(t *testing.T) {
	tf, log := fakeTerraform(t, "", "* default\n  other\n")
	if err := tf.Destroy(context.Background(), testItem(), nil); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if strings.Contains(string(calls), "destroy") || strings.Contains(string(calls), "workspace select") {
		t.Fatalf("destroy ran without a workspace:\n%s", calls)
	}

	tf, log = fakeTerraform(t, "", "  default\n* billing-api-pr-1-abc-1234\n")
	if err := tf.Destroy(context.Background(), testItem(), nil); err != nil {
		t.Fatal(err)
	}
	if calls, _ := os.ReadFile(log); !strings.Contains(string(calls), "destroy -auto-approve") {
		t.Fatalf("destroy did not run:\n%s", calls)
	}
}
