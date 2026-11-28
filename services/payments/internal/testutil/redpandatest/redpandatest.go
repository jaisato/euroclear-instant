// Package redpandatest manages a shared Redpanda container for integration tests.
package redpandatest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const image = "redpandadata/redpanda:v26.3.1"

// Cluster wraps a single-node Redpanda container started via testcontainers-go.
type Cluster struct {
	container testcontainers.Container
	Brokers   []string
}

var (
	sharedMu sync.Mutex
	shared   *Cluster
)

// Shared returns a process-wide Redpanda container started lazily. Call
// CleanupShared from TestMain after m.Run().
func Shared(t testing.TB) *Cluster {
	t.Helper()
	sharedMu.Lock()
	defer sharedMu.Unlock()

	if shared != nil {
		return shared
	}
	c, err := start()
	if err != nil {
		t.Fatalf("start shared redpanda: %v", err)
	}
	shared = c
	return shared
}

// CleanupShared terminates the shared Redpanda container if started.
func CleanupShared() {
	sharedMu.Lock()
	c := shared
	shared = nil
	sharedMu.Unlock()
	if c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = c.container.Terminate(ctx)
	}
}

func start() (*Cluster, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Pre-bind an ephemeral host port so Redpanda advertises the exact external address.
	req := testcontainers.ContainerRequest{
		Image:        image,
		ExposedPorts: []string{"9092/tcp", "9644/tcp"},
		Entrypoint:   []string{"/bin/sh", "-c"},
		Cmd: []string{
			"while [ ! -f /tmp/rp-start.sh ]; do sleep 0.1; done; exec /bin/sh /tmp/rp-start.sh",
		},
		WaitingFor: wait.ForLog("Successfully started Redpanda").WithStartupTimeout(90 * time.Second),
	}

	// Start container first without waiting for Redpanda log, copy start script with mapped port.
	req.WaitingFor = nil
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("redpandatest: start container: %w", err)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("redpandatest: host: %w", err)
	}
	mappedPort, err := ctr.MappedPort(ctx, "9092/tcp")
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("redpandatest: mapped port: %w", err)
	}

	brokerAddr := fmt.Sprintf("%s:%s", host, mappedPort.Port())
	script := fmt.Sprintf(
		"#!/bin/sh\nexec rpk redpanda start --mode=dev-container --smp=1 --memory=512M "+
			"--overprovisioned --kafka-addr=PLAINTEXT://0.0.0.0:9092 "+
			"--advertise-kafka-addr=PLAINTEXT://%s\n",
		brokerAddr,
	)
	if err := ctr.CopyToContainer(ctx, []byte(script), "/tmp/rp-start.sh", 0o755); err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("redpandatest: copy start script: %w", err)
	}

	if err := wait.ForLog("Successfully started Redpanda").WithStartupTimeout(90*time.Second).WaitUntilReady(ctx, ctr); err != nil {
		_ = ctr.Terminate(ctx)
		return nil, fmt.Errorf("redpandatest: wait ready: %w", err)
	}

	return &Cluster{
		container: ctr,
		Brokers:   []string{brokerAddr},
	}, nil
}
