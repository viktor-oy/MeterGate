package config_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/config"
	"github.com/stretchr/testify/assert"
)

func TestLoadConfig(t *testing.T) {
	tempDir := t.TempDir()
	yamlPath := filepath.Join(tempDir, "metergate.yml")

	yamlContent := `
server:
  port: 8080
  apiKeyHeader: x-api-key
proxy:
  upstreamUrl: http://localhost:8000
cache:
  l1:
    apiKeyTtlSeconds: 30
plans:
  free:
    displayName: Free Tier
    shardCount: 1
    groups:
      api:
        limit: 10
        unit: minute
protectedRoutes:
  - id: api
    method: GET
    pathPrefix: /api
    upstreamPath: /api
    planGroup: api
`
	err := os.WriteFile(yamlPath, []byte(yamlContent), 0644)
	assert.NoError(t, err)

	cfg, err := config.LoadConfig(yamlPath)
	assert.NoError(t, err)
	assert.NotNil(t, cfg)
	assert.Equal(t, 8080, cfg.Server.Port)
	assert.Equal(t, "x-api-key", cfg.Server.ApiKeyHeader)

	assert.Len(t, cfg.Plans, 1)
	assert.Equal(t, "Free Tier", cfg.Plans["free"].DisplayName)
	assert.Equal(t, 1, cfg.Plans["free"].ShardCount)

	assert.Len(t, cfg.ProtectedRoutes, 1)
	assert.Equal(t, "api", cfg.ProtectedRoutes[0].ID)
}

func TestInitRedisClient_FailFast(t *testing.T) {
	// Unset REDIS_HOST to trigger fail-fast behavior
	os.Unsetenv("REDIS_HOST")

	_, err := config.InitRedisClient()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "REDIS_HOST environment variable is required")
}

func TestLoadConfig_MissingUpstreamUrl(t *testing.T) {
	t.Setenv("METERGATE_UPSTREAM_URL", "")
	tempDir := t.TempDir()
	yamlPath := filepath.Join(tempDir, "metergate-missing.yml")

	yamlContent := `
server:
  port: 8080
proxy:
  upstreamUrl: ""
`
	err := os.WriteFile(yamlPath, []byte(yamlContent), 0644)
	assert.NoError(t, err)

	_, err = config.LoadConfig(yamlPath)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "upstreamUrl is required")
}

func TestRedisPoolConfigFromEnv(t *testing.T) {
	t.Run("defaults keep a warm floor of half the pool", func(t *testing.T) {
		t.Setenv("REDIS_POOL_SIZE", "")
		t.Setenv("REDIS_MIN_IDLE_CONNS", "")
		cfg, err := config.RedisPoolConfigFromEnv()
		assert.NoError(t, err)
		assert.Equal(t, 10*runtime.GOMAXPROCS(0), cfg.PoolSize)
		assert.Equal(t, cfg.PoolSize/2, cfg.MinIdleConns)
	})
	t.Run("explicit values", func(t *testing.T) {
		t.Setenv("REDIS_POOL_SIZE", "80")
		t.Setenv("REDIS_MIN_IDLE_CONNS", "64")
		cfg, err := config.RedisPoolConfigFromEnv()
		assert.NoError(t, err)
		assert.Equal(t, config.RedisPoolConfig{PoolSize: 80, MinIdleConns: 64}, cfg)
	})
	t.Run("min idle may be disabled", func(t *testing.T) {
		t.Setenv("REDIS_POOL_SIZE", "")
		t.Setenv("REDIS_MIN_IDLE_CONNS", "0")
		cfg, err := config.RedisPoolConfigFromEnv()
		assert.NoError(t, err)
		assert.Equal(t, 0, cfg.MinIdleConns)
	})
	for _, tc := range []struct{ pool, minIdle string }{{"0", ""}, {"abc", ""}, {"10", "11"}, {"10", "-1"}} {
		t.Run("rejects pool="+tc.pool+" minIdle="+tc.minIdle, func(t *testing.T) {
			t.Setenv("REDIS_POOL_SIZE", tc.pool)
			t.Setenv("REDIS_MIN_IDLE_CONNS", tc.minIdle)
			_, err := config.RedisPoolConfigFromEnv()
			assert.Error(t, err)
		})
	}
}

func TestLoadConfig_UpstreamURLEnvOverride(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "metergate.yml")
	assert.NoError(t, os.WriteFile(yamlPath, []byte(minimalYAML), 0644))

	t.Setenv("METERGATE_UPSTREAM_URL", "")
	cfg, err := config.LoadConfig(yamlPath)
	assert.NoError(t, err)
	assert.Equal(t, "http://upstream:80", cfg.Proxy.UpstreamUrl)

	t.Setenv("METERGATE_UPSTREAM_URL", "http://localhost:8000")
	cfg, err = config.LoadConfig(yamlPath)
	assert.NoError(t, err)
	assert.Equal(t, "http://localhost:8000", cfg.Proxy.UpstreamUrl)
}

func TestLoadConfig_UpstreamURLEnvSatisfiesRequirement(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "metergate.yml")
	assert.NoError(t, os.WriteFile(yamlPath, []byte("proxy:\n  upstreamUrl: \"\"\ncache:\n  l1:\n    apiKeyTtlSeconds: 30\n"), 0644))

	t.Setenv("METERGATE_UPSTREAM_URL", "http://localhost:8000")
	cfg, err := config.LoadConfig(yamlPath)
	assert.NoError(t, err)
	assert.Equal(t, "http://localhost:8000", cfg.Proxy.UpstreamUrl)
}

const minimalYAML = "proxy:\n  upstreamUrl: http://upstream:80\ncache:\n  l1:\n    apiKeyTtlSeconds: 30\n"

func TestLoadConfig_L1APIKeyTTL(t *testing.T) {
	yamlPath := filepath.Join(t.TempDir(), "metergate.yml")
	assert.NoError(t, os.WriteFile(yamlPath, []byte(minimalYAML), 0644))

	t.Run("from the file", func(t *testing.T) {
		t.Setenv("METERGATE_L1_API_KEY_TTL_SECONDS", "")
		cfg, err := config.LoadConfig(yamlPath)
		assert.NoError(t, err)
		assert.Equal(t, 30, cfg.Cache.L1.ApiKeyTtlSeconds)
	})
	t.Run("env overrides the file", func(t *testing.T) {
		t.Setenv("METERGATE_L1_API_KEY_TTL_SECONDS", "120")
		cfg, err := config.LoadConfig(yamlPath)
		assert.NoError(t, err)
		assert.Equal(t, 120, cfg.Cache.L1.ApiKeyTtlSeconds)
	})
	for _, v := range []string{"0", "-5", "30s", "abc"} {
		t.Run("rejects env "+v, func(t *testing.T) {
			t.Setenv("METERGATE_L1_API_KEY_TTL_SECONDS", v)
			_, err := config.LoadConfig(yamlPath)
			assert.ErrorContains(t, err, "METERGATE_L1_API_KEY_TTL_SECONDS")
		})
	}
	t.Run("rejects a file without it", func(t *testing.T) {
		t.Setenv("METERGATE_L1_API_KEY_TTL_SECONDS", "")
		noTTL := filepath.Join(t.TempDir(), "metergate.yml")
		assert.NoError(t, os.WriteFile(noTTL, []byte("proxy:\n  upstreamUrl: http://upstream:80\n"), 0644))
		_, err := config.LoadConfig(noTTL)
		assert.ErrorContains(t, err, "cache.l1.apiKeyTtlSeconds")
	})
}
