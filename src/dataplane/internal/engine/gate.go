package engine

import (
	"context"
	"strings"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/overload"
	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/policy"
	"github.com/valyala/fasthttp"
)

// gate decides whether a request may go upstream.
type gate struct {
	limiter   *overload.Limiter // nil: never shed
	policy    policy.Engine
	keyHeader string
}

// evalContext views the parsed head as strings, without copying. Only valid until the head is reset.
func (g *gate) evalContext(h *fasthttp.RequestHeader) policy.EvaluationContext {
	return policy.EvaluationContext{
		APIKey: b2s(apiKey(h, g.keyHeader)),
		Method: b2s(h.Method()),
		Path:   b2s(requestPath(h.RequestURI())),
	}
}

// tryAdmit decides from memory only; ok is false when the key is not in L1.
func (g *gate) tryAdmit(ec policy.EvaluationContext) (policy.PolicyDecision, bool) {
	return g.policy.TryEvaluate(ec)
}

// resolve may block on Redis, so it runs off the event loop.
func (g *gate) resolve(ctx context.Context, ec policy.EvaluationContext) policy.PolicyDecision {
	return g.policy.Evaluate(ctx, ec)
}

// cloneEvalContext copies a context so it outlives the session's buffers (L1-miss path only).
func cloneEvalContext(ec policy.EvaluationContext) policy.EvaluationContext {
	return policy.EvaluationContext{
		APIKey:   strings.Clone(ec.APIKey),
		Method:   strings.Clone(ec.Method),
		Path:     strings.Clone(ec.Path),
		ClientIP: strings.Clone(ec.ClientIP),
	}
}
