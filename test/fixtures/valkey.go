//go:build integration

package fixtures

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	valkeyadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port"
)

// NewTestValkey starts a valkey/valkey:9.2-alpine container and returns a
// port.CacheStore backed by it. Registers t.Cleanup to terminate the container.
// Skipped when testing.Short() is true (Docker required).
func NewTestValkey(t *testing.T) port.CacheStore {
	t.Helper()
	return valkeyadapter.NewCache(NewTestValkeyClient(t))
}

// NewTestValkeyClient starts a valkey/valkey:9.2-alpine container and returns a
// client connected to it. Registers t.Cleanup to close the client and terminate
// the container. Skipped when testing.Short() is true (Docker required).
func NewTestValkeyClient(t *testing.T) *redis.Client {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping integration test: -short flag set (Docker required)")
	}

	ctx := context.Background()

	req := testcontainers.ContainerRequest{
		Image:        "valkey/valkey:9.2-alpine",
		ExposedPorts: []string{"6379/tcp"},
		WaitingFor: wait.ForLog("Ready to accept connections").
			WithStartupTimeout(60 * time.Second),
	}

	container, host, port, err := startWithMappedPort(ctx, req, func(ctx context.Context, c testcontainers.Container) (string, error) {
		p, err := c.MappedPort(ctx, "6379")
		return p.Port(), err
	})
	if err != nil {
		t.Fatalf("fixtures.NewTestValkey: start container: %v", err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	addr := fmt.Sprintf("%s:%s", host, port)
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })

	return client
}
