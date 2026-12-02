package provider

import (
	"context"
	"os"
	"testing"

	"github.com/example/ephemeral-platform/internal/environment"
)

// Set TEST_DATABASE_URL to a disposable PostgreSQL database to run this test.
func TestDatabaseSchemasReuseOnePool(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	wrapped := WithDatabaseSchemas(Demo{PreviewDomain: "preview.test"}, url).(*databaseSchemas)
	item := testItem()
	item.DatabaseSchema = "preview_pool_test"
	item.Resources.DatabaseMode = environment.DatabaseSharedSchema
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := wrapped.Provision(ctx, item, func(environment.Status, string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if err := wrapped.Destroy(ctx, item, nil); err != nil {
			t.Fatal(err)
		}
	}
	if opened := wrapped.db.Stats().OpenConnections; opened != 1 {
		t.Fatalf("open connections = %d, want one reused connection", opened)
	}
}
