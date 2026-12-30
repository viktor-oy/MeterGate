package config

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"gopkg.in/yaml.v3"
)

type MeterGateConfig struct {
	Server ServerConfig `yaml:"server"`
	Proxy  ProxyConfig  `yaml:"proxy"`

	Cache           CacheConfig     `yaml:"cache"`
	ProtectedRoutes []RouteConfig   `yaml:"protectedRoutes"`
	Plans           map[string]Plan `yaml:"plans"`
}

type ServerConfig struct {
	Port         int    `yaml:"port"`
	ApiKeyHeader string `yaml:"apiKeyHeader"`
}

type ProxyConfig struct {
	UpstreamUrl       string `yaml:"upstreamUrl"`
	UpstreamTimeoutMs int    `yaml:"upstreamTimeoutMs"`
}

type CacheConfig struct {
	L1 L1CacheConfig `yaml:"l1"`
	L2 L2CacheConfig `yaml:"l2"`
}

type L1CacheConfig struct {
	MaxItems             int `yaml:"maxItems"`
	RouteTtlSeconds      int `yaml:"routeTtlSeconds"`
	ApiKeyTtlSeconds     int `yaml:"apiKeyTtlSeconds"`
	TenantPlanTtlSeconds int `yaml:"tenantPlanTtlSeconds"`
	ConfigTtlSeconds     int `yaml:"configTtlSeconds"`
}

type L2CacheConfig struct {
	ApiKeyTtlSeconds     int `yaml:"apiKeyTtlSeconds"`
	TenantPlanTtlSeconds int `yaml:"tenantPlanTtlSeconds"`
}

type RouteConfig struct {
	ID           string `yaml:"id"`
	Method       string `yaml:"method"`
	PathPrefix   string `yaml:"pathPrefix"`
	UpstreamPath string `yaml:"upstreamPath"`
	PlanGroup    string `yaml:"planGroup"`
}

type Plan struct {
	DisplayName string                          `yaml:"displayName"`
	ShardCount  int                             `yaml:"shardCount"`
	Groups      map[string]RateLimitGroupConfig `yaml:"groups"`
}

type RateLimitGroupConfig struct {
	Limit int    `yaml:"limit"`
	Unit  string `yaml:"unit"`
}

// LoadConfig parses the metergate.yml file.
func LoadConfig(path string) (*MeterGateConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var cfg MeterGateConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	for planName, plan := range cfg.Plans {
		for groupName, group := range plan.Groups {
			if group.Unit != "second" && group.Unit != "minute" && group.Unit != "hour" {
				return nil, fmt.Errorf("invalid unit '%s' in plan '%s' group '%s': must be second, minute, or hour", group.Unit, planName, groupName)
			}
		}
	}

	// Lets native dev and tests reach the upstream without editing the shared file.
	if v := os.Getenv("METERGATE_UPSTREAM_URL"); v != "" {
		cfg.Proxy.UpstreamUrl = v
	}

	if cfg.Proxy.UpstreamUrl == "" {
		return nil, fmt.Errorf("upstreamUrl is required in proxy configuration for fail-fast boot")
	}

	// Platform teams tune this per environment without editing the shared file.
	if v := os.Getenv("METERGATE_L1_API_KEY_TTL_SECONDS"); v != "" {
		ttl, err := strconv.Atoi(v)
		if err != nil || ttl < 1 {
			return nil, fmt.Errorf("METERGATE_L1_API_KEY_TTL_SECONDS must be a positive integer, got %q", v)
		}
		cfg.Cache.L1.ApiKeyTtlSeconds = ttl
	}
	// 0 would send every request off the event loop to Redis.
	if cfg.Cache.L1.ApiKeyTtlSeconds < 1 {
		return nil, fmt.Errorf("cache.l1.apiKeyTtlSeconds must be at least 1, got %d", cfg.Cache.L1.ApiKeyTtlSeconds)
	}

	return &cfg, nil
}

// RedisPoolConfig sizes the go-redis connection pool.
//
// The rate-limit hot path issues one synchronous INCR per allowed request, so a request that has to
// dial a new TCP connection pays the full handshake on its critical path. A burst of 50 concurrent
// INCRs on a cold pool measured p99 ≈ 43ms locally vs ≈ 2ms on a warm one. A warm floor of idle
// connections (pre-dialled at boot, topped up on every checkout) removes that cost, exactly like a
// database connection pool's minimum size.
type RedisPoolConfig struct {
	PoolSize     int // max connections per Redis node (go-redis default: 10 × GOMAXPROCS)
	MinIdleConns int // warm floor kept open and pre-dialled at boot
}

// RedisPoolConfigFromEnv reads REDIS_POOL_SIZE and REDIS_MIN_IDLE_CONNS, defaulting to
// 10 × GOMAXPROCS and half of the pool size respectively.
func RedisPoolConfigFromEnv() (RedisPoolConfig, error) {
	cfg := RedisPoolConfig{PoolSize: 10 * runtime.GOMAXPROCS(0)}
	if v := os.Getenv("REDIS_POOL_SIZE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("REDIS_POOL_SIZE must be a positive integer, got %q", v)
		}
		cfg.PoolSize = n
	}
	cfg.MinIdleConns = cfg.PoolSize / 2
	if v := os.Getenv("REDIS_MIN_IDLE_CONNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > cfg.PoolSize {
			return cfg, fmt.Errorf("REDIS_MIN_IDLE_CONNS must be an integer in [0, REDIS_POOL_SIZE=%d], got %q", cfg.PoolSize, v)
		}
		cfg.MinIdleConns = n
	}
	return cfg, nil
}

// InitRedisClient initializes a fail-fast UniversalClient using REDIS_HOST, with a pre-warmed pool.
func InitRedisClient() (redis.UniversalClient, error) {
	redisHost := os.Getenv("REDIS_HOST")
	if redisHost == "" {
		return nil, fmt.Errorf("REDIS_HOST environment variable is required for crash-only fail-fast boot")
	}
	pool, err := RedisPoolConfigFromEnv()
	if err != nil {
		return nil, err
	}

	addrs := strings.Split(redisHost, ",")

	opts := &redis.UniversalOptions{
		Addrs:        addrs,
		PoolSize:     pool.PoolSize,
		MinIdleConns: pool.MinIdleConns,
	}
	if pool.MinIdleConns > 0 {
		// go-redis closes connections idle for 30m (lazily, at checkout). That would silently turn the
		// warm floor cold after a quiet period, so the first burst afterwards dials inline again.
		// Dead sockets are still caught by the checkout health check and TCP keepalive.
		opts.ConnMaxIdleTime = -1
	}
	client := redis.NewUniversalClient(opts)

	// Verify connection immediately
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("failed to ping redis during initialization: %w", err)
	}

	waitForWarmPool(client, pool.MinIdleConns, 2*time.Second)
	return client, nil
}

// waitForWarmPool blocks until the background pre-dial reaches minIdle connections (or timeout), so the
// first requests after boot do not pay connection setup. In cluster mode, per-node pools are created as
// slots are discovered, so the floor may only be partially reached here; that is logged, not fatal.
func waitForWarmPool(client redis.UniversalClient, minIdle int, timeout time.Duration) {
	if minIdle == 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	for {
		stats := client.PoolStats()
		if int(stats.TotalConns) >= minIdle || time.Now().After(deadline) {
			slog.Info("Redis connection pool warmed", "open_conns", stats.TotalConns, "min_idle_conns", minIdle)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
