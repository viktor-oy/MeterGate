// Package app wires the Data Plane together. main and the integration tests both start it
// through New and Run, so tests exercise the production bootstrap.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/cache"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/config"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/proxy"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

const (
	defaultConfigPath  = "/app/config/metergate.yml"
	defaultProxyPort   = 8080
	defaultMetricsPort = 6060
	drainTimeout       = 10 * time.Second
)

// App is a configured Data Plane, ready to Run.
type App struct {
	cfg       *config.MeterGateConfig
	redis     redis.UniversalClient
	l1        *cache.L1Cache
	limiter   *policy.RateLimiter
	policy    *policy.CoreEngine
	upstream  *url.URL
	proxyLn   net.Listener
	metricsLn net.Listener
	ready     chan struct{}

	disableZeroAlloc bool
}

// New reads the environment and config exactly as production does, connects to Redis and
// binds both ports. Port 0 picks a free port.
func New() (*App, error) {
	configPath := os.Getenv("METERGATE_CONFIG_PATH")
	if configPath == "" {
		configPath = defaultConfigPath
	}
	slog.Info("Loading configuration", "path", configPath)
	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return nil, err
	}
	upstream, err := url.Parse(cfg.Proxy.UpstreamUrl)
	if err != nil {
		return nil, fmt.Errorf("invalid upstreamUrl: %w", err)
	}

	proxyPort, err := port("METERGATE_PORT", cfg.Server.Port, defaultProxyPort)
	if err != nil {
		return nil, err
	}
	metricsPort, err := port("METERGATE_METRICS_PORT", 0, defaultMetricsPort)
	if err != nil {
		return nil, err
	}

	rc, err := config.InitRedisClient()
	if err != nil {
		return nil, fmt.Errorf("redis: %w", err)
	}

	a := &App{cfg: cfg, redis: rc, upstream: upstream, ready: make(chan struct{})}
	a.disableZeroAlloc, _ = strconv.ParseBool(os.Getenv("DISABLE_ZERO_ALLOC"))
	a.l1 = cache.NewL1Cache(cfg.Cache.L1.ApiKeyTtlSeconds)
	a.limiter = policy.NewRateLimiter(rc)
	if a.policy, err = policy.NewCoreEngine(cfg, a.l1, a.limiter, rc); err != nil {
		rc.Close()
		return nil, err
	}

	if a.proxyLn, err = net.Listen("tcp", ":"+strconv.Itoa(proxyPort)); err != nil {
		rc.Close()
		return nil, err
	}
	if a.metricsLn, err = net.Listen("tcp", ":"+strconv.Itoa(metricsPort)); err != nil {
		a.proxyLn.Close()
		rc.Close()
		return nil, err
	}
	return a, nil
}

// port reads env, then the config value, then the default. An explicit 0 means "any free port".
func port(env string, configured, def int) (int, error) {
	if v, ok := os.LookupEnv(env); ok && v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 0 || p > 65535 {
			return 0, fmt.Errorf("%s must be a port number, got %q", env, v)
		}
		return p, nil
	}
	if configured != 0 {
		return configured, nil
	}
	return def, nil
}

func (a *App) ProxyAddr() string   { return a.proxyLn.Addr().String() }
func (a *App) MetricsAddr() string { return a.metricsLn.Addr().String() }

// Ready is closed once both servers accept traffic.
func (a *App) Ready() <-chan struct{} { return a.ready }

// Run serves until ctx is cancelled, then drains in-flight requests, flushes rate-limit counts
// and releases everything it holds.
func (a *App) Run(ctx context.Context) error {
	defer a.redis.Close()

	if a.disableZeroAlloc {
		slog.Warn("DISABLE_ZERO_ALLOC chaos flag is ENABLED. sync.Pool is bypassed.")
	}
	telemetry.DataplaneInfo.WithLabelValues(strconv.FormatBool(a.disableZeroAlloc)).Set(1)

	// The aggregator outlives the traffic server so the last counts are flushed after the drain.
	aggCtx, stopAgg := context.WithCancel(context.Background())
	aggDone := a.limiter.StartBackgroundAggregator(aggCtx)
	sweepCtx, stopSweep := context.WithCancel(context.Background())
	a.l1.StartSweeper(sweepCtx)
	defer stopSweep()

	diag := &http.Server{Handler: a.diagnostics()}
	traffic := &http.Server{
		Handler: proxy.NewProxyHandler(a.policy, proxy.NewMeterGateProxy(a.upstream, a.disableZeroAlloc)),
	}

	errc := make(chan error, 2)
	serve := func(name string, srv *http.Server, ln net.Listener) {
		slog.Info("Starting "+name, "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("%s: %w", name, err)
		}
	}
	go serve("diagnostics server", diag, a.metricsLn)
	go serve("MeterGate Data Plane", traffic, a.proxyLn)
	close(a.ready)

	var runErr error
	select {
	case <-ctx.Done():
		slog.Info("Shutdown signal received, draining traffic...")
	case runErr = <-errc:
		slog.Error("Server failed", "error", runErr)
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	if err := traffic.Shutdown(drainCtx); err != nil {
		slog.Error("Traffic server forced to shutdown", "error", err)
	}
	stopAgg()
	<-aggDone
	if err := diag.Shutdown(drainCtx); err != nil {
		slog.Error("Diagnostics server forced to shutdown", "error", err)
	}
	slog.Info("All servers gracefully stopped.")
	return runErr
}

func (a *App) diagnostics() http.Handler {
	mux := http.NewServeMux()
	// Liveness: no Redis check. The DP keeps enforcing through a Redis outage, so restarting it would only hurt.
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})
	// Readiness: Redis reachable, so global sums and new keys can be resolved.
	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
		if err := a.redis.Ping(r.Context()).Err(); err != nil {
			http.Error(w, "Redis Disconnected", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.Handle("/metrics", promhttp.Handler())
	return mux
}
