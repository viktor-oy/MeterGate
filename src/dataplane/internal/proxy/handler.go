package proxy

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
)

// ProxyHandler handles all incoming HTTP traffic for the Reverse Proxy.
type ProxyHandler struct {
	engine policy.Engine
	proxy  *MeterGateProxy
}

func NewProxyHandler(engine policy.Engine, proxy *MeterGateProxy) *ProxyHandler {
	return &ProxyHandler{
		engine: engine,
		proxy:  proxy,
	}
}

func (h *ProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	apiKey := extractAPIKey(r)
	evalCtx := policy.EvaluationContext{
		APIKey:   apiKey,
		Method:   r.Method,
		Path:     r.URL.Path,
		ClientIP: r.RemoteAddr,
	}

	decision := h.engine.Evaluate(r.Context(), evalCtx)
	writeRateLimitHeaders(w, decision)

	if !decision.Allowed {
		status := reasonToStatus(decision.Reason)
		http.Error(w, decision.Reason, status)
		return
	}

	// Forward the request to the upstream via our proxy
	startUpstream := time.Now()
	h.proxy.ServeHTTP(w, r)
	telemetry.ProxyUpstreamDuration.WithLabelValues(decision.RouteID, decision.Plan).Observe(time.Since(startUpstream).Seconds())
}



// Shared helpers
func extractAPIKey(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return auth[7:]
	}
	return r.Header.Get("x-api-key")
}

func writeRateLimitHeaders(w http.ResponseWriter, d policy.PolicyDecision) {
	if d.Plan != "" {
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(d.Remaining))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(d.Reset.Unix(), 10))
	}
	if d.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(d.RetryAfter/time.Second), 10))
	}
}

func reasonToStatus(reason string) int {
	switch reason {
	case policy.ReasonMissingHeader, policy.ReasonInvalidKey:
		return http.StatusUnauthorized
	case policy.ReasonRateLimited:
		return http.StatusTooManyRequests
	case policy.ReasonRouteNotFound:
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}
