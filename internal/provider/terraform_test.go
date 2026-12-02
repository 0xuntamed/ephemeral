package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example/ephemeral-platform/internal/environment"
)

// fakeTerraform writes a stub binary that logs its arguments and answers `output -json`
// and `workspace list` the way Terraform does, including stderr noise.
func fakeTerraform(t *testing.T, previewURL, workspaces string) (Terraform, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
shift
echo "$*" >> "` + log + `"
echo "Warning: provider deprecation" >&2
case "$1 $2" in
  "output -json") echo '{"preview_url":{"value":"` + previewURL + `"},"ecs_service_arn":{"value":"arn:ecs"}}' ;;
  "workspace list") printf '` + workspaces + `' ;;
esac
`
	binary := filepath.Join(dir, "terraform")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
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
	tf, log := fakeTerraform(t, "", `* default\n  other\n`)
	if err := tf.Destroy(context.Background(), testItem(), nil); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if strings.Contains(string(calls), "destroy") || strings.Contains(string(calls), "workspace select") {
		t.Fatalf("destroy ran without a workspace:\n%s", calls)
	}

	tf, log = fakeTerraform(t, "", `  default\n* billing-api-pr-1-abc-1234\n`)
	if err := tf.Destroy(context.Background(), testItem(), nil); err != nil {
		t.Fatal(err)
	}
	if calls, _ := os.ReadFile(log); !strings.Contains(string(calls), "destroy -auto-approve") {
		t.Fatalf("destroy did not run:\n%s", calls)
	}
}
