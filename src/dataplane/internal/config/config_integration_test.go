//go:build integration

package config_test

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/config"
	"github.com/stretchr/testify/require"
)

// The rate-limit hot path must not pay TCP connection setup: InitRedisClient returns with the warm
// floor already dialled, and a concurrent burst within that floor opens no new connections.
func TestInitRedisClient_Integration_PrewarmsPool(t *testing.T) {
	if os.Getenv("REDIS_HOST") == "" {
		t.Setenv("REDIS_HOST", "localhost:6379")
	}
	t.Setenv("REDIS_POOL_SIZE", "64")
	t.Setenv("REDIS_MIN_IDLE_CONNS", "48")

	client, err := config.InitRedisClient()
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	require.GreaterOrEqual(t, int(client.PoolStats().TotalConns), 48, "pool not pre-warmed at boot")

	before := client.PoolStats().Misses
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client.Ping(context.Background())
		}()
	}
	wg.Wait()
	require.Equal(t, before, client.PoolStats().Misses, "burst within the warm floor had to dial new connections")
}
