package policy

import (
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/config"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus"
)

type metricKey struct{ route, plan, reason string }

// decisionMetrics are children of the labelled policy metrics, made once at startup so a
// decision doesn't hash labels and lock the vecs.
type decisionMetrics struct {
	eval  prometheus.Observer
	count prometheus.Counter
}

func newDecisionMetrics(route, plan, reason string) decisionMetrics {
	decision := "deny"
	if reason == ReasonAllowed {
		decision = "allow"
	}
	return decisionMetrics{
		eval:  telemetry.PolicyEvalDuration.WithLabelValues(route, plan),
		count: telemetry.PolicyDecisions.WithLabelValues(decision, reason, route, plan),
	}
}

// decisionMetricsFor covers every decision the config can produce.
func decisionMetricsFor(cfg *config.MeterGateConfig) map[metricKey]decisionMetrics {
	m := map[metricKey]decisionMetrics{}
	for _, reason := range []string{ReasonMissingHeader, ReasonInvalidKey, ReasonRouteNotFound, ReasonInternalError} {
		m[metricKey{"", "", reason}] = newDecisionMetrics("", "", reason)
	}
	for _, r := range cfg.ProtectedRoutes {
		for plan := range cfg.Plans {
			for _, reason := range []string{ReasonAllowed, ReasonRateLimited} {
				m[metricKey{r.ID, plan, reason}] = newDecisionMetrics(r.ID, plan, reason)
			}
		}
	}
	return m
}
