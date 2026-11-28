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
		terminate(c.container)
	}
}

func terminate(ctr testcontainers.Container) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = ctr.Terminate(ctx)
}

func start() (*Cluster, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Wait on a second sentinel file (/tmp/rp-ready) written AFTER /tmp/rp-start.sh
	// finishes copying so the container never executes a partial script.
	req := testcontainers.ContainerRequest{
		Image:        image,
		ExposedPorts: []string{"9092/tcp"},
		Entrypoint:   []string{"/bin/sh", "-c"},
		Cmd: []string{
			"while [ ! -f /tmp/rp-ready ]; do sleep 0.1; done; exec /bin/sh /tmp/rp-start.sh",
		},
	}

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("redpandatest: start container: %w", err)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		terminate(ctr)
		return nil, fmt.Errorf("redpandatest: host: %w", err)
	}
	mappedPort, err := ctr.MappedPort(ctx, "9092/tcp")
	if err != nil {
		terminate(ctr)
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
		terminate(ctr)
		return nil, fmt.Errorf("redpandatest: copy start script: %w", err)
	}
	if err := ctr.CopyToContainer(ctx, []byte("ok"), "/tmp/rp-ready", 0o644); err != nil {
		terminate(ctr)
		return nil, fmt.Errorf("redpandatest: copy ready sentinel: %w", err)
	}

	ready := wait.ForAll(
		wait.ForLog("Successfully started Redpanda"),
		wait.ForListeningPort("9092/tcp"),
	).WithDeadline(90 * time.Second)
	if err := ready.WaitUntilReady(ctx, ctr); err != nil {
		terminate(ctr)
		return nil, fmt.Errorf("redpandatest: wait ready: %w", err)
	}

	return &Cluster{
		container: ctr,
		Brokers:   []string{brokerAddr},
	}, nil
}
