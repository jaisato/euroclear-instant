// Package redistest provisions an ephemeral Redis 8 container via
// testcontainers-go for sanctions and velocity integration tests.
package redistest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const image = "redis:8-alpine"

// Instance holds a shared Redis container for a test package.
type Instance struct {
	container testcontainers.Container
	URL       string
}

var (
	sharedMu  sync.Mutex
	sharedRef *Instance
)

// Start launches a Redis 8 testcontainer.
func Start(ctx context.Context) (*Instance, error) {
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForLog("Ready to accept connections").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		return nil, fmt.Errorf("redistest: start container: %w", err)
	}
	host, err := ctr.Host(ctx)
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("redistest: host: %w", err)
	}
	port, err := ctr.MappedPort(ctx, "6379/tcp")
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("redistest: port: %w", err)
	}
	return &Instance{
		container: ctr,
		URL:       fmt.Sprintf("redis://%s:%s/0", host, port.Port()),
	}, nil
}

// Shared returns a process-wide Redis Instance started lazily on first use.
func Shared(t *testing.T) *Instance {
	t.Helper()
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if sharedRef == nil {
		inst, err := Start(context.Background())
		if err != nil {
			t.Fatalf("start shared redis: %v", err)
		}
		sharedRef = inst
	}
	return sharedRef
}

// CleanupShared terminates the shared Redis container; invoke from TestMain.
func CleanupShared() {
	sharedMu.Lock()
	inst := sharedRef
	sharedRef = nil
	sharedMu.Unlock()
	if inst != nil && inst.container != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = inst.container.Terminate(ctx)
	}
}

// NewClient returns a connected go-redis client and flushes DB 0 so each test
// starts with a clean keyspace.
func (i *Instance) NewClient(t *testing.T) *redis.Client {
	t.Helper()
	opts, err := redis.ParseURL(i.URL)
	if err != nil {
		t.Fatalf("redistest: parse url: %v", err)
	}
	client := redis.NewClient(opts)
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		_ = client.Close()
		t.Fatalf("redistest: flushdb: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}
