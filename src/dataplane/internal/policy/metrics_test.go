package policy

import (
	"testing"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/config"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestDecisionMetricsCoverTheConfig(t *testing.T) {
	cfg := &config.MeterGateConfig{
		ProtectedRoutes: []config.RouteConfig{{ID: "graphql"}, {ID: "tickets"}},
		Plans:           map[string]config.Plan{"free": {}, "pro": {}},
	}
	m := decisionMetricsFor(cfg)
	if len(m) != 4+2*2*2 { // 4 reasons without a route, allowed and rate-limited per route and plan
		t.Fatalf("%d children", len(m))
	}
	e := &CoreEngine{metrics: m}
	for _, d := range []PolicyDecision{
		{Allowed: true, Reason: ReasonAllowed, RouteID: "tickets", Plan: "pro"},
		{Reason: ReasonMissingHeader},
		{Allowed: true, Reason: ReasonAllowed, RouteID: "tickets", Plan: "added-later"}, // not pre-made
	} {
		before := testutil.ToFloat64(newDecisionMetrics(d.RouteID, d.Plan, d.Reason).count)
		e.observe(time.Now(), d)
		if got := testutil.ToFloat64(newDecisionMetrics(d.RouteID, d.Plan, d.Reason).count) - before; got != 1 {
			t.Fatalf("%+v counted %v times", d, got)
		}
	}
}
