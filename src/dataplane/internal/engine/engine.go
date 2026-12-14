// Package engine is the traffic path: our own event loops (epoll, kqueue, io_uring) drive an
// I/O-free HTTP session per connection. net/http is not used here.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"runtime"
	"strings"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/overload"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
)

// Config is what app hands an engine. Port 0 picks a free port.
type Config struct {
	Name            string // IO_ENGINE: "auto" or one of Supported()
	Port            int
	Upstream        string // host:port
	UpstreamTimeout time.Duration
	Policy          policy.Engine
	KeyHeader       string
	Loops           int  // 0 means GOMAXPROCS
	PinCPUs         bool // one CPU per loop thread (Linux)
	Grace           time.Duration
	Overload        *overload.Limiter // sheds with 503 before the policy; nil: never
	// Unauthorized gets the client IP of every 401. It runs on a loop thread, so it must not block.
	Unauthorized func(netip.Addr)
}

// Engine serves the proxy port until ctx is cancelled, then drains within Config.Grace.
type Engine interface {
	Name() string
	Addr() string
	Loops() int
	Run(ctx context.Context) error
}

// ErrUnsupported marks an engine this kernel or sandbox can't run; "auto" then tries the next one.
var ErrUnsupported = errors.New("not supported here")

type candidate struct {
	name  string
	build func(Config) (Engine, error)
}

// Supported lists the engines for this OS in "auto" order.
func Supported() []string {
	names := make([]string, len(candidates))
	for i, c := range candidates {
		names[i] = c.name
	}
	return names
}

// New builds the engine cfg.Name asks for and binds its listeners.
func New(cfg Config) (Engine, error) { return pick(cfg, candidates) }

func pick(cfg Config, cands []candidate) (Engine, error) {
	name := cfg.Name
	if name == "" {
		name = "auto"
	}
	cfg = withDefaults(cfg)
	for i, c := range cands {
		if name != "auto" && name != c.name {
			continue
		}
		e, err := c.build(cfg)
		if err == nil {
			return e, nil
		}
		if name == "auto" && i < len(cands)-1 && errors.Is(err, ErrUnsupported) {
			slog.Warn("I/O engine unavailable, falling back", "engine", c.name, "reason", err)
			continue
		}
		return nil, fmt.Errorf("%s engine: %w", c.name, err)
	}
	have := make([]string, len(cands))
	for i, c := range cands {
		have[i] = c.name
	}
	return nil, fmt.Errorf("IO_ENGINE=%q is not available on %s (have: auto, %s)", name, runtime.GOOS, strings.Join(have, ", "))
}

func withDefaults(cfg Config) Config {
	if cfg.Loops <= 0 {
		cfg.Loops = runtime.GOMAXPROCS(0) // Go ≥ 1.25 sizes this from the cgroup CPU limit
	}
	if cfg.UpstreamTimeout <= 0 {
		cfg.UpstreamTimeout = 30 * time.Second
	}
	if cfg.Grace <= 0 {
		cfg.Grace = 10 * time.Second
	}
	return cfg
}

func sessionTimeouts(cfg Config) timeouts {
	return timeouts{upstream: cfg.UpstreamTimeout, idle: 60 * time.Second, head: 10 * time.Second, write: 30 * time.Second}
}
