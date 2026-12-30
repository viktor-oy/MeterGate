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
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/cache"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/config"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/engine"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/overload"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/shield"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

const (
	defaultConfigPath  = "/app/config/metergate.yml"
	defaultProxyPort   = 8080
	defaultMetricsPort = 6060
	defaultKeyHeader   = "x-api-key"
	drainTimeout       = 10 * time.Second

	// A client is blocked in XDP after this many 401s with no gap longer than the window.
	defaultShield401s     = 20
	defaultShieldWindow   = 10 * time.Second
	defaultShieldBlockFor = time.Minute

	defaultOverloadMin       = 8
	defaultOverloadTolerance = 2.0
)

// App is a configured Data Plane, ready to Run.
type App struct {
	cfg       *config.MeterGateConfig
	redis     redis.UniversalClient
	l1        *cache.L1Cache
	limiter   *policy.RateLimiter
	policy    *policy.CoreEngine
	engine    engine.Engine
	overload  *overload.Limiter // nil unless OVERLOAD_MAX_INFLIGHT is set
	shield    *shield.Shield    // nil unless SHIELD_IFACE is set
	detector  *shield.Detector
	metricsLn net.Listener
	ready     chan struct{}
}

// New reads the environment and config exactly as production does, connects to Redis and
// binds both ports. Port 0 picks a free port. IO_ENGINE picks the event loop (default auto)
// and IO_PIN_CPUS=true pins each loop thread to one CPU (Linux). SHIELD_IFACE attaches the XDP
// shield to that interface (Linux); startup fails if it can't. OVERLOAD_MAX_INFLIGHT turns on
// adaptive load shedding.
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
	slog.Info("API key cache", "l1TtlSeconds", cfg.Cache.L1.ApiKeyTtlSeconds)
	upstream, err := upstreamAddr(cfg.Proxy.UpstreamUrl)
	if err != nil {
		return nil, err
	}
	pin := false
	if v := os.Getenv("IO_PIN_CPUS"); v != "" {
		if pin, err = strconv.ParseBool(v); err != nil {
			return nil, fmt.Errorf("IO_PIN_CPUS must be true or false, got %q", v)
		}
	}
	iface := os.Getenv("SHIELD_IFACE")
	threshold, window, blockFor, err := shieldSettings()
	if err != nil {
		return nil, err
	}
	shedder, err := overloadSettings()
	if err != nil {
		return nil, err
	}
	keyHeader := cfg.Server.ApiKeyHeader
	if keyHeader == "" {
		keyHeader = defaultKeyHeader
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

	a := &App{cfg: cfg, redis: rc, overload: shedder, ready: make(chan struct{})}
	a.l1 = cache.NewL1Cache(cfg.Cache.L1.ApiKeyTtlSeconds)
	a.limiter = policy.NewRateLimiter(rc)
	if a.policy, err = policy.NewCoreEngine(cfg, a.l1, a.limiter, rc); err != nil {
		rc.Close()
		return nil, err
	}

	if a.metricsLn, err = net.Listen("tcp", ":"+strconv.Itoa(metricsPort)); err != nil {
		rc.Close()
		return nil, err
	}
	var report func(netip.Addr)
	if iface != "" {
		a.detector = shield.NewDetector(threshold, window, blockFor, func(ip netip.Addr, ttl time.Duration) error {
			return a.shield.Block(ip, ttl)
		})
		report = a.detector.Report
	}
	a.engine, err = engine.New(engine.Config{
		Name:            os.Getenv("IO_ENGINE"),
		Port:            proxyPort,
		Upstream:        upstream,
		UpstreamTimeout: time.Duration(cfg.Proxy.UpstreamTimeoutMs) * time.Millisecond,
		Policy:          a.policy,
		KeyHeader:       keyHeader,
		PinCPUs:         pin,
		Grace:           drainTimeout,
		Overload:        a.overload,
		Unauthorized:    report,
	})
	if err != nil {
		a.metricsLn.Close()
		rc.Close()
		return nil, err
	}
	if iface != "" {
		ap, _ := netip.ParseAddrPort(a.engine.Addr())
		if a.shield, err = shield.Open(iface, int(ap.Port())); err != nil {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			a.engine.Run(ctx) // already cancelled: releases the listeners
			a.metricsLn.Close()
			rc.Close()
			return nil, err
		}
		slog.Info("XDP shield attached", "iface", iface, "port", ap.Port(), "after", threshold, "window", window.String(), "blockFor", blockFor.String())
	}
	return a, nil
}

// overloadSettings reads OVERLOAD_*. Shedding is off unless OVERLOAD_MAX_INFLIGHT is set; the
// limit starts there and moves between OVERLOAD_MIN_INFLIGHT and it.
func overloadSettings() (*overload.Limiter, error) {
	v := os.Getenv("OVERLOAD_MAX_INFLIGHT")
	if v == "" {
		return nil, nil
	}
	cfg := overload.Config{Tolerance: defaultOverloadTolerance}
	var err error
	if cfg.Max, err = strconv.Atoi(v); err != nil || cfg.Max < 1 {
		return nil, fmt.Errorf("OVERLOAD_MAX_INFLIGHT must be a positive integer, got %q", v)
	}
	cfg.Min = min(defaultOverloadMin, cfg.Max)
	if v := os.Getenv("OVERLOAD_MIN_INFLIGHT"); v != "" {
		if cfg.Min, err = strconv.Atoi(v); err != nil || cfg.Min < 1 || cfg.Min > cfg.Max {
			return nil, fmt.Errorf("OVERLOAD_MIN_INFLIGHT must be between 1 and OVERLOAD_MAX_INFLIGHT (%d), got %q", cfg.Max, v)
		}
	}
	if v := os.Getenv("OVERLOAD_LATENCY_TOLERANCE"); v != "" {
		if cfg.Tolerance, err = strconv.ParseFloat(v, 64); err != nil || !(cfg.Tolerance > 1) {
			return nil, fmt.Errorf("OVERLOAD_LATENCY_TOLERANCE must be a number above 1, got %q", v)
		}
	}
	slog.Info("Overload shedding on", "max", cfg.Max, "min", cfg.Min, "tolerance", cfg.Tolerance)
	return overload.New(cfg), nil
}

func shieldSettings() (threshold int, window, blockFor time.Duration, err error) {
	threshold, window, blockFor = defaultShield401s, defaultShieldWindow, defaultShieldBlockFor
	if v := os.Getenv("SHIELD_401_THRESHOLD"); v != "" {
		if threshold, err = strconv.Atoi(v); err != nil || threshold < 1 {
			return 0, 0, 0, fmt.Errorf("SHIELD_401_THRESHOLD must be a positive integer, got %q", v)
		}
	}
	for _, d := range []struct {
		env string
		dst *time.Duration
	}{{"SHIELD_401_WINDOW", &window}, {"SHIELD_BLOCK_FOR", &blockFor}} {
		if v := os.Getenv(d.env); v != "" {
			if *d.dst, err = time.ParseDuration(v); err != nil || *d.dst <= 0 {
				return 0, 0, 0, fmt.Errorf("%s must be a positive duration, got %q", d.env, v)
			}
		}
	}
	return threshold, window, blockFor, nil
}

// upstreamAddr accepts http://host[:port] only: no TLS, and the request URI is forwarded as is.
func upstreamAddr(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid upstreamUrl: %w", err)
	}
	if u.Scheme != "http" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("upstreamUrl %q: want http://host[:port] with no path", raw)
	}
	p := u.Port()
	if p == "" {
		p = "80"
	}
	return net.JoinHostPort(u.Hostname(), p), nil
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

func (a *App) ProxyAddr() string   { return a.engine.Addr() }
func (a *App) MetricsAddr() string { return a.metricsLn.Addr().String() }
func (a *App) EngineName() string  { return a.engine.Name() }

// Ready is closed once both servers accept traffic.
func (a *App) Ready() <-chan struct{} { return a.ready }

// Run serves until ctx is cancelled, then drains in-flight requests, flushes rate-limit counts
// and releases everything it holds.
func (a *App) Run(ctx context.Context) error {
	defer a.redis.Close()

	telemetry.SetDataplaneInfo(a.engine.Name())
	telemetry.TrackOverload(a.overload)
	slog.Info("I/O engine selected", "engine", a.engine.Name(), "loops", a.engine.Loops(), "gomaxprocs", runtime.GOMAXPROCS(0))

	// The aggregator outlives the traffic loops so the last counts are flushed after the drain.
	aggCtx, stopAgg := context.WithCancel(context.Background())
	aggDone := a.limiter.StartBackgroundAggregator(aggCtx)
	bgCtx, stopBg := context.WithCancel(context.Background())
	a.l1.StartSweeper(bgCtx)
	defer stopBg()
	if a.overload != nil {
		go a.overload.Run(bgCtx)
	}
	if a.shield != nil {
		telemetry.TrackXDP(a.shield.Stats)
		detectorDone := make(chan struct{})
		go func() { a.detector.Run(bgCtx); close(detectorDone) }()
		defer func() {
			telemetry.TrackXDP(nil)
			stopBg()
			<-detectorDone
			if err := a.shield.Close(); err != nil {
				slog.Error("XDP shield detach failed", "error", err)
			}
		}()
	}

	diag := &http.Server{Handler: a.diagnostics()}
	diagErr := make(chan error, 1)
	go func() {
		slog.Info("Starting diagnostics server", "addr", a.metricsLn.Addr().String())
		if err := diag.Serve(a.metricsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			diagErr <- fmt.Errorf("diagnostics server: %w", err)
		}
	}()

	trafficCtx, stopTraffic := context.WithCancel(ctx)
	defer stopTraffic()
	trafficErr := make(chan error, 1)
	slog.Info("Starting MeterGate Data Plane", "addr", a.engine.Addr())
	go func() { trafficErr <- a.engine.Run(trafficCtx) }()
	close(a.ready)

	var runErr error
	select {
	case <-ctx.Done():
		slog.Info("Shutdown signal received, draining traffic...")
		runErr = <-trafficErr
	case runErr = <-trafficErr:
		if runErr == nil {
			runErr = errors.New("traffic engine stopped")
		}
	case runErr = <-diagErr:
		stopTraffic()
		<-trafficErr
	}
	if runErr != nil {
		slog.Error("Data Plane failed", "error", runErr)
	}

	stopAgg()
	<-aggDone
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := diag.Shutdown(shutCtx); err != nil {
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
