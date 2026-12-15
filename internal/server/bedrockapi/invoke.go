// Package bedrockapi implements Bedrock-shaped InvokeModel and native Converse ingresses.
package bedrockapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/inferplane/inferplane/internal/audit"
	"github.com/inferplane/inferplane/internal/bodystore"
	"github.com/inferplane/inferplane/internal/clientctx"
	"github.com/inferplane/inferplane/internal/filter"
	"github.com/inferplane/inferplane/internal/governance"
	"github.com/inferplane/inferplane/internal/keystore"
	"github.com/inferplane/inferplane/internal/live"
	"github.com/inferplane/inferplane/internal/metrics"
	"github.com/inferplane/inferplane/internal/pricing"
	"github.com/inferplane/inferplane/internal/principal"
	"github.com/inferplane/inferplane/internal/router"
	"github.com/inferplane/inferplane/internal/sensitivity"
	"github.com/inferplane/inferplane/internal/server/requestpolicy"
	"github.com/inferplane/inferplane/internal/telemetry"
	"github.com/inferplane/inferplane/internal/tokenest"
	"github.com/inferplane/inferplane/internal/tracing"
	"github.com/inferplane/inferplane/pkg/schema"
	"github.com/inferplane/inferplane/pkg/ulid"
	"github.com/inferplane/inferplane/providers"
	"go.opentelemetry.io/otel/trace"
)

const (
	ingressName        = "bedrock"
	rejectedModelLabel = "_rejected"
)

type InvokeHandler struct {
	r                  *router.Router
	holder             *live.Holder
	aud                *audit.Writer
	gov                *governance.Governor
	metrics            *metrics.Metrics
	mask               *filter.Masking
	teamPolicy         func(team string) (keystore.TeamRecord, bool)
	bodies             *bodystore.Recorder
	content            requestpolicy.ContentExport // nil-safe: governed content export off when nil
	usage              *telemetry.Collector        // nil-safe: usage telemetry off when nil (control-plane mode)
	streaming          bool
	converse           bool
	preflightInspector sensitivity.Inspector // startup-only injection; nil uses the built-in inspector
}

// NewConverseHandlerMetrics shares the Invoke ingress's auth-independent
// routing, policy, admission and per-attempt settlement pipeline.
func NewConverseHandlerMetrics(r *router.Router, holder *live.Holder, aud *audit.Writer, gov *governance.Governor, m *metrics.Metrics, streaming bool) *InvokeHandler {
	h := NewInvokeHandlerMetrics(r, holder, aud, gov, m, streaming)
	h.converse = true
	return h
}

func (h *InvokeHandler) protocol() string {
	if h.converse {
		return "bedrock-converse"
	}
	return "bedrock"
}

func (h *InvokeHandler) serves(ct router.ChainTarget) bool {
	if !h.converse {
		return servesBedrockIngress(ct.Provider.Name())
	}
	native, ok := ct.Provider.(interface{ SupportsBedrockConverse(string) bool })
	return ok && native.SupportsBedrockConverse(ct.Upstream)
}

func (h *InvokeHandler) servable(model string) bool {
	chain, _, err := h.r.ResolveChain(model)
	if err != nil {
		return false
	}
	for _, ct := range chain {
		if h.serves(ct) {
			return true
		}
	}
	return false
}

func NewInvokeHandler(r *router.Router, holder *live.Holder, streaming bool) *InvokeHandler {
	return &InvokeHandler{r: r, holder: holder, streaming: streaming}
}

func NewInvokeHandlerMetrics(r *router.Router, holder *live.Holder, aud *audit.Writer, gov *governance.Governor, m *metrics.Metrics, streaming bool) *InvokeHandler {
	return &InvokeHandler{
		r: r, holder: holder, aud: aud, gov: gov, metrics: m, streaming: streaming,
	}
}

func (h *InvokeHandler) SetMasking(m *filter.Masking) { h.mask = m }

func (h *InvokeHandler) SetTeamPolicy(fn func(team string) (keystore.TeamRecord, bool)) {
	h.teamPolicy = fn
}

// SetUsageCollector enables per-request usage telemetry (control-plane mode);
// nil-safe, mirrors anthropicapi.
func (h *InvokeHandler) SetUsageCollector(c *telemetry.Collector) { h.usage = c }

func (h *InvokeHandler) SetBodyRecorder(r *bodystore.Recorder) { h.bodies = r }

// SetContentExport enables governed egress content export (observability rules).
func (h *InvokeHandler) SetContentExport(f requestpolicy.ContentExport) { h.content = f }

func (h *InvokeHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			// An undeclared length over server.max_request_bytes gets the same
			// 413 as a declared one (server.maxBytesMiddleware).
			writeErr(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeErr(w, http.StatusBadRequest, "could not read request body")
		return
	}
	if h.converse {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || object == nil {
			writeErr(w, http.StatusBadRequest, "invalid Converse request object")
			return
		}
		// Reject ambiguous/malformed structures before financial admission.
		// Incomplete inspection alone does NOT reject a native request; privacy
		// rules below remain responsible for its opaque-content disposition.
		if _, err := h.inspectConverseStructure(req.Context(), raw); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid Converse request structure")
			return
		}
	}

	// Parsed is observation-only. Bedrock requests are always forwarded from
	// RawBody so unknown fields and prompt-cache bytes remain untouched.
	var parsed schema.ChatRequest
	_ = json.Unmarshal(raw, &parsed)

	urlID := req.PathValue("modelId")
	model, fallbackSource, resolved := resolveModel(h.r, h.holder, urlID)
	if fallbackSource != "" {
		w.Header().Set("x-inferplane-model-fallback", model)
		req = req.WithContext(audit.WithModelFallback(req.Context(), urlID, model, fallbackSource))
		h.r.ObserveModelFallback(urlID, model, fallbackSource)
	}

	tctx := tracing.Extract(req.Context(), req.Header)
	tctx, span := tracing.Start(tctx, "invoke "+model)
	defer span.End()
	req = req.WithContext(tctx)
	tracing.SetGenAIRequest(span, model)
	traceID := tracing.TraceID(tctx)

	p, ok := principal.From(req.Context())
	if !ok {
		tracing.SetStatus(span, false, "no principal")
		writeErr(w, http.StatusUnauthorized, "no principal")
		return
	}
	if !resolved {
		h.audit(req.Context(), p, urlID, "", &audit.OutcomeRef{Status: http.StatusNotFound}, false, traceID)
		h.metrics.ObserveRequest(ingressName, rejectedModelLabel, "", p.Team, http.StatusNotFound, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, "unknown model")
		writeErr(w, http.StatusNotFound, "model not found")
		return
	}
	// ADR-041: budget-tier substitution — see anthropicapi's identical seam
	// for the full rationale. Native Bedrock ingress hand-rolls resolution
	// (resolveModel above, not router.ResolveModel) so it needs its own call
	// site, or it would be a cost-leak path around the same policy the other
	// two ingresses enforce.
	requestedModel := model // resolved PRE-TIER model; raw client aliases/fallbacks are already handled
	if served, tierSubstituted := h.r.SubstituteTier(p, model); tierSubstituted {
		// ADR-041: substitution never denies. SubstituteTier checks the
		// target is routed and allowed in general, but not that any of its
		// providers serves THIS ingress — committing such a target would
		// turn a served request into a 404 below the moment the budget tier
		// activates. An unservable target means the substitution is ignored,
		// not the request denied.
		if h.servable(served) {
			h.metrics.ObserveModelSubstitution(p.Team, model, served)
			req = req.WithContext(audit.WithSubstitutedFrom(req.Context(), model))
			model = served
			tracing.SetGenAIRequest(span, model)
			w.Header().Set("x-inferplane-substituted-model", model)
		}
	}
	if !h.r.Allows(p, model) {
		h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: http.StatusForbidden, Error: audit.DenyModelNotAllowed.Ptr()}, false, traceID)
		h.metrics.ObserveRequest(ingressName, model, "", p.Team, http.StatusForbidden, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, "model not allowed")
		writeErr(w, http.StatusForbidden, "model not allowed for this key")
		return
	}

	chain, st, err := h.r.ResolveChain(model)
	if err != nil {
		h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: http.StatusNotFound}, false, traceID)
		h.metrics.ObserveRequest(ingressName, rejectedModelLabel, "", p.Team, http.StatusNotFound, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, "unknown model")
		writeErr(w, http.StatusNotFound, "model not found")
		return
	}
	// ResolveChain may have appended a cross-model fallback's targets (D5)
	// AFTER the allow-list check above already ran against `model` alone —
	// re-check those targets' model or a key allowed only `model` would
	// silently reach the fallback model.
	chain = router.FilterModelAllowed(chain, func(m string) bool { return h.r.Allows(p, m) })
	filtered := make([]router.ChainTarget, 0, len(chain))
	for _, ct := range chain {
		if h.serves(ct) {
			filtered = append(filtered, ct)
		}
	}
	noBedrockTarget := len(filtered) == 0
	chain = filtered

	var teamRec keystore.TeamRecord
	if h.teamPolicy != nil || p.TeamSnapshotLoaded {
		if rec, ok := requestpolicy.TeamSnapshot(p, h.teamPolicy); ok {
			teamRec = rec
		}
	}
	if len(teamRec.AllowedRegions) > 0 {
		chain = router.FilterRegions(chain, teamRec.AllowedRegions)
	}
	result, routeErr := h.r.RouteRequest(req.Context(), router.RequestRoutingInput{
		Principal: p, Protocol: h.protocol(), RawBody: raw, RequestedModel: requestedModel,
		Model: model, Chain: chain, State: st, AllowedRegions: teamRec.AllowedRegions,
		SessionHint: requestpolicy.SessionHint(req),
		Redactor:    requestpolicy.CombinedRedactor(h.mask, p.Team),
		Compatible:  h.serves,
	})
	req = requestpolicy.Observe(w, req, result, h.metrics)
	if routeErr != nil {
		// Legacy filtered-chain errors retain their established wire/audit shape.
		// The chain is NEVER restored, even when no policy was applicable.
		if !requestpolicy.Active(result.Decision) {
			if noBedrockTarget {
				h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: http.StatusNotFound}, false, traceID)
				h.metrics.ObserveRequest(ingressName, model, "", p.Team, http.StatusNotFound, time.Since(start).Seconds(), 0)
				tracing.SetStatus(span, false, "no bedrock target")
				writeErr(w, http.StatusNotFound, "model not found")
				return
			}
			if len(chain) == 0 && len(teamRec.AllowedRegions) > 0 {
				h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: http.StatusForbidden, Error: audit.DenyRegionBlocked.Ptr()}, false, traceID)
				h.metrics.ObserveRequest(ingressName, model, "", p.Team, http.StatusForbidden, time.Since(start).Seconds(), 0)
				tracing.SetStatus(span, false, "region blocked")
				writeErr(w, http.StatusForbidden, "no allowed-region target for model")
				return
			}
		}
		reason := result.Decision.Reason
		h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: http.StatusForbidden, Error: &reason}, false, traceID)
		h.metrics.ObserveRequest(ingressName, rejectedModelLabel, "", p.Team, http.StatusForbidden, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, reason)
		writeErr(w, http.StatusForbidden, routeErr.Error())
		return
	}
	model, chain, st = result.Model, result.Chain, result.State
	tracing.SetGenAIRequest(span, model)
	if result.MaskRequired {
		if len(result.SanitizedBody) == 0 || json.Unmarshal(result.SanitizedBody, &parsed) != nil {
			failed := "masking_failed"
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: http.StatusBadRequest, Error: &failed}, false, traceID)
			writeErr(w, http.StatusBadRequest, "request could not be PII-masked")
			return
		}
		raw = result.SanitizedBody
	}

	piiMasked := result.Decision.Masked
	if h.mask.Enabled(p.Team) && (h.mask.Control == nil || !result.Decision.Masked) {
		var masked []byte
		var n int
		var err error
		if h.converse || h.mask.Control != nil {
			// Native Converse includes tool, reasoning and opaque blocks that
			// the legacy text-only masker cannot prove safe. Use the complete
			// redactor with independent reinspection and fail closed.
			masked, err = requestpolicy.CombinedRedactor(h.mask, p.Team).Redact(req.Context(), "bedrock", raw)
			n = 0
			if err == nil && !bytes.Equal(masked, raw) {
				n = 1
			}
		} else {
			masked, n, err = maskBody(raw, h.mask.Filter)
		}
		// A masking error and an unreadable result are the same refusal.
		var reparsed schema.ChatRequest
		if err == nil && n > 0 {
			err = json.Unmarshal(masked, &reparsed)
		}
		if err != nil {
			// Observe already ran after RouteRequest; nil metrics adds the
			// refusal's evidence without a second routing-decision count.
			result.Decision.Reason = "mask_failed"
			req = requestpolicy.Observe(w, req, result, nil)
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: http.StatusBadRequest, Error: &result.Decision.Reason}, false, traceID)
			h.metrics.ObserveRequest(ingressName, model, chain[0].ProviderName, p.Team, http.StatusBadRequest, time.Since(start).Seconds(), 0)
			tracing.SetStatus(span, false, "pii mask failed")
			writeErr(w, http.StatusBadRequest, "request could not be PII-masked")
			return
		}
		if n > 0 {
			raw = masked
			parsed = reparsed
			piiMasked = true
			if h.mask.Control == nil {
				h.metrics.ObservePIIMask(p.Team, n)
			} else {
				result.Decision.Masked = true
				if len(result.Decision.Policies) == 0 {
					result.Decision.Reason = "optional_mask"
				}
				req = requestpolicy.Observe(w, req, result, nil)
			}
		}
	}

	table := st.Pricing()
	// Context-window fast-fail (same rule and rationale as anthropicapi's —
	// estimate-only, before PreCheck, clear message; deliberate per-package
	// duplication like subjectOf). The same estimate feeds PreCheck.
	est := tokenest.Estimate(h.protocol(), raw)
	if win := requestpolicy.LocalContextWindow(st, model, chain); win > 0 {
		if est > win {
			msg := fmt.Sprintf("prompt is too long: %d tokens > %d maximum (gateway estimate; model %s has a %d-token context window). Compact the conversation or reduce the input.", est, win, model, win)
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: http.StatusBadRequest}, piiMasked, traceID)
			h.metrics.ObserveRequest(ingressName, model, chain[0].ProviderName, p.Team, http.StatusBadRequest, time.Since(start).Seconds(), 0)
			tracing.SetStatus(span, false, "context window exceeded")
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
	}
	// Pricing guard (ADR-030): with pricing.on_missing "block", refuse a
	// request whose resolved targets have no rate rather than serving it and
	// billing 0. Covers the routes boot validation cannot see (UI-write
	// models, fallback-appended targets). Same table used to settle below.
	// NOT gated on h.gov: on_missing "block" is a pricing setting, and a
	// deployment with governance off would otherwise serve unpriced traffic free.
	if dec := requestpolicy.PricingGuard(table, pricedTargets(chain), raw); !dec.Allowed {
		audit.SetGovernance(req.Context(), dec.Governance)
		h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: dec.Status, Error: dec.Code.Ptr()}, false, traceID)
		h.metrics.ObserveRequest(ingressName, model, chain[0].ProviderName, p.Team, dec.Status, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, "pricing missing")
		writeErr(w, dec.Status, dec.Reason)
		return
	}
	if h.gov != nil {
		dec := h.gov.PreCheck(subjectOf(p), keyPolicyOf(p), est)
		if !dec.Allowed {
			audit.SetGovernance(req.Context(), dec.Governance)
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: dec.Status, Error: dec.Code.Ptr()}, piiMasked, traceID)
			h.metrics.ObserveRequest(ingressName, model, chain[0].ProviderName, p.Team, dec.Status, time.Since(start).Seconds(), 0)
			tracing.SetStatus(span, false, "governance deny")
			writeErr(w, dec.Status, dec.Reason)
			return
		}
		req = requestpolicy.WithAdmission(req, dec.Admission)
		defer dec.Admission.Close()
	}

	h.audit(req.Context(), p, model, chain[0].Upstream, nil, piiMasked, traceID)

	for i, ct := range chain {
		upHeaders := req.Header.Clone()
		tracing.Inject(req.Context(), upHeaders)
		pr := &providers.ProxyRequest{
			Model: ct.Model, Upstream: ct.Upstream, Parsed: &parsed,
			RawBody: raw, Headers: upHeaders, Stream: h.streaming,
			IngressProtocol:  h.protocol(),
			GuardrailID:      teamRec.GuardrailID,
			GuardrailVersion: teamRec.GuardrailVersion,
		}
		last := i == len(chain)-1
		// crossModelNext: the next target (if any) serves a different model
		// than this one — a D5 model-level fallback boundary, not just a
		// different provider for the same model.
		crossModelNext := !last && chain[i+1].Model != ct.Model
		if i > 0 {
			w.Header().Set("x-inferplane-fallback", ct.ProviderName)
			if ct.Model != model {
				w.Header().Set("x-inferplane-model-fallback", ct.Model)
			}
		}
		reservedReq, finishBudget, reserveErr := requestpolicy.ReserveBudget(req, h.gov, p, ct, st, raw, requestpolicy.AdmissionFrom(req))
		if reserveErr != nil {
			status := requestpolicy.BudgetStatus(reserveErr)
			requestpolicy.BudgetErrorHeaders(w, reserveErr)
			audit.SetGovernance(req.Context(), governance.DenialGovernance(reserveErr))
			h.audit(req.Context(), p, model, ct.Upstream, &audit.OutcomeRef{Status: status, Error: audit.DenyBudgetAuthorityUnavailable.Ptr()}, false, traceID)
			writeErr(w, status, "budget authority unavailable")
			return
		}
		defer finishBudget() // also retain authority if a provider panics
		attemptReq := reservedReq.WithContext(audit.WithRoutingAttempt(reservedReq.Context(), ct.Model, ct.ProviderName, ct.DataBoundary))
		attemptReq = requestpolicy.WithAffinityAttempt(attemptReq, h.r, result.AffinityToken, ct)
		audit.BeginAttempt(attemptReq.Context(), ct.ProviderName, ct.Model)
		var retriable bool
		if h.streaming {
			retriable = h.serveStream(w, attemptReq, ct.Provider, pr, p, ct.Model, ct.ProviderName, ct.Identity, ct.Upstream, last, crossModelNext, start, table)
		} else {
			retriable = h.serveComplete(w, attemptReq, ct.Provider, pr, p, ct.Model, ct.ProviderName, ct.Identity, ct.Upstream, last, crossModelNext, start, table)
		}
		if retriable {
			// Safety net: the serve path already ended the attempt (a no-op then).
			audit.EndOpenAttempt(attemptReq.Context(), audit.AttemptUpstreamError, 0)
		}
		finishBudget()
		if !retriable {
			return
		}
		h.r.RecordResult(ct.ProviderName, ct.Identity, false)
		reason := "upstream_error"
		if crossModelNext {
			reason = "model_not_found"
		}
		h.metrics.ObserveFallback(ct.Model, ct.ProviderName, chain[i+1].ProviderName, reason)
	}
}

func (h *InvokeHandler) inspectConverseStructure(ctx context.Context, raw []byte) (sensitivity.Result, error) {
	inspector := h.preflightInspector
	if inspector == nil {
		inspector = sensitivity.NewInspector()
	}
	if selective, ok := inspector.(sensitivity.SelectiveInspector); ok {
		return selective.InspectWithMode(ctx, "bedrock", raw, sensitivity.StructureOnly)
	}
	return inspector.Inspect(ctx, "bedrock", raw)
}

// isModelNotFound reports whether an upstream response looks like a "model
// not found" rejection rather than an unrelated client error — a plain 404,
// or a 400 whose body names a Bedrock ValidationException (Bedrock's actual
// shape for a model not enabled/available in that region). Deliberately
// narrow: only these are ever retried across a D5 model-level fallback
// boundary; any other 4xx stays a client error.
func isModelNotFound(statusCode int, body []byte) bool {
	if statusCode == http.StatusNotFound {
		return true
	}
	return statusCode == http.StatusBadRequest && bytes.Contains(body, []byte("ValidationException"))
}

// errModelNotFound applies isModelNotFound to an upstream error's status and body.
func errModelNotFound(err error) bool {
	var ue *providers.UpstreamError
	return errors.As(err, &ue) && isModelNotFound(ue.HTTPStatus(), ue.Body)
}

func (h *InvokeHandler) serveComplete(w http.ResponseWriter, req *http.Request, prov providers.Provider, pr *providers.ProxyRequest, p keystore.Principal, model, providerName, identity, upstream string, last, crossModelNext bool, start time.Time, table *pricing.Table) (retriable bool) {
	resp, err := prov.Complete(req.Context(), pr)
	if err != nil {
		if !last && h.retryError(err, crossModelNext) {
			requestpolicy.EndRetriedAttempt(req.Context(), err, 0, crossModelNext && errModelNotFound(err))
			return true
		}
		requestpolicy.EndAttemptOnError(req.Context(), err)
		var ue *providers.UpstreamError
		if errors.As(err, &ue) {
			st := ue.HTTPStatus()
			writeErr(w, st, upstreamErrMessage(ue.Body, "bedrock upstream error"))
			h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, st, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
			recordSpanResponse(req, prov.Name(), upstream, nil, false)
			h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, st, time.Since(start).Seconds(), 0)
			return false
		}
		writeErr(w, http.StatusBadGateway, "bedrock upstream error")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, http.StatusBadGateway, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false)
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, http.StatusBadGateway, time.Since(start).Seconds(), 0)
		return false
	}
	if resp == nil {
		if !last {
			// No response and no error: no upstream status to note.
			requestpolicy.EndRetriedAttempt(req.Context(), nil, 0, false)
			return true
		}
		audit.EndOpenAttempt(req.Context(), audit.AttemptUpstreamError, 0)
		writeErr(w, http.StatusBadGateway, "bedrock upstream error")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, http.StatusBadGateway, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false)
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, http.StatusBadGateway, time.Since(start).Seconds(), 0)
		return false
	}
	if !last && (resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests || (crossModelNext && isModelNotFound(resp.StatusCode, resp.RawBody))) {
		requestpolicy.EndRetriedAttempt(req.Context(), nil, resp.StatusCode, crossModelNext && isModelNotFound(resp.StatusCode, resp.RawBody))
		return true
	}
	// The provider exchange is over: close the attempt before settlement and
	// body capture so those never count toward its duration.
	audit.EndOpenAttempt(req.Context(), requestpolicy.AttemptStatusForHTTP(resp.StatusCode), resp.StatusCode)
	if resp.Headers != nil {
		copyUpstreamHeaders(w.Header(), resp.Headers)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		writeErr(w, resp.StatusCode, "bedrock upstream error")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, resp.StatusCode, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false)
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, resp.StatusCode, time.Since(start).Seconds(), 0)
		return false
	}

	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	var usage *audit.UsageRef
	var cost *audit.CostRef
	if resp.Parsed != nil {
		if u := resp.Parsed.Usage; u != nil {
			if u.InputTokens != nil {
				w.Header().Set("X-Amzn-Bedrock-Input-Token-Count", strconv.FormatInt(*u.InputTokens, 10))
			}
			if u.OutputTokens != nil {
				w.Header().Set("X-Amzn-Bedrock-Output-Token-Count", strconv.FormatInt(*u.OutputTokens, 10))
			}
		}
		usage = usageRef(resp.Parsed.Usage)
		cost = h.settle(p, providerName, model, upstream, resp.Parsed.Usage, table, requestpolicy.AdmissionFrom(req))
		requestpolicy.SettleBudget(req, cost, resp.Parsed.Usage, resp.StatusCode/100 == 2)
		h.observeTokens(model, providerName, p.Team, resp.Parsed.Usage)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(resp.RawBody)
	h.r.RecordResult(providerName, identity, true)
	if resp.Parsed != nil && resp.Parsed.Usage != nil {
		requestpolicy.RecordSuccess(req)
	}

	recID := ulid.New()
	var bodyRef string
	if h.bodies != nil {
		bodyRef = h.bodies.Capture(recID, p.Team, pr.RawBody, resp.RawBody)
	}
	h.content.Export(req.Context(), requestpolicy.ContentRecord{RecordID: recID, Team: p.Team, Account: p.AccountSubject(), Ingress: h.protocol(),
		Model: model, Upstream: upstream, TraceID: tracing.TraceID(req.Context()), Request: pr.RawBody, Response: resp.RawBody})
	if !h.converse && resp.StatusCode/100 == 2 {
		tap := clientctx.AutoModeTapFor(req.Context(), pr.Parsed) // nil when auto mode evidence is off
		tap.ObserveResponse(resp.Parsed)
		h.recordAutoMode(req.Context(), tap)
	}
	h.auditCompleted(req.Context(), recID, p, model, upstream, resp.StatusCode, usage, cost, tracing.TraceID(req.Context()), bodyRef, pr.GuardrailID, pr.GuardrailVersion)
	recordSpanSettled(req, prov.Name(), providerName, upstream, usage, cost, true, false)
	h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, resp.StatusCode, time.Since(start).Seconds(), 0)
	return false
}

func (h *InvokeHandler) serveStream(w http.ResponseWriter, req *http.Request, prov providers.Provider, pr *providers.ProxyRequest, p keystore.Principal, model, providerName, identity, upstream string, last, crossModelNext bool, start time.Time, table *pricing.Table) (retriable bool) {
	seq, err := prov.Stream(req.Context(), pr)
	if err != nil {
		if !last && h.retryError(err, crossModelNext) {
			requestpolicy.EndRetriedAttempt(req.Context(), err, 0, crossModelNext && errModelNotFound(err))
			return true
		}
		requestpolicy.EndAttemptOnError(req.Context(), err)
		var ue *providers.UpstreamError
		if errors.As(err, &ue) {
			st := ue.HTTPStatus()
			writeErr(w, st, upstreamErrMessage(ue.Body, "bedrock upstream error"))
			h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, st, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
			recordSpanResponse(req, prov.Name(), upstream, nil, false)
			h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, st, time.Since(start).Seconds(), 0)
			return false
		}
		writeErr(w, http.StatusBadGateway, "bedrock upstream error")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, http.StatusBadGateway, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false)
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, http.StatusBadGateway, time.Since(start).Seconds(), 0)
		return false
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		audit.EndOpenAttempt(req.Context(), audit.AttemptUpstreamError, 0)
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, http.StatusInternalServerError, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false)
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, http.StatusInternalServerError, time.Since(start).Seconds(), 0)
		return false
	}

	h.r.RecordResult(providerName, identity, true)
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Amzn-Bedrock-Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	enc := eventstream.NewEncoder()
	var usage *audit.UsageRef
	var lastUsage *schema.Usage
	var ttft float64
	var streamCompleted, streamFailed bool
	// Auto mode evidence reads Anthropic-format chunks only: InvokeModel,
	// never Converse (ADR-057). nil when off or Converse.
	var tap *clientctx.AutoModeTap
	if !h.converse {
		tap = clientctx.AutoModeTapFor(req.Context(), pr.Parsed)
	}
	// partialFinish records a stream that broke mid-flight: 200 is already
	// committed, so the failure surfaces as an exception frame on the wire
	// and a Partial audit record — mirroring anthropicapi's
	// auditCompletedPartial path, never a clean 200 completion record.
	partialFinish := func(cause error) bool {
		requestpolicy.EndStreamAttempt(req.Context(), false, cause)
		if writeExceptionFrame(w, enc, "internalServerException", "stream interrupted") == nil {
			flusher.Flush()
		}
		// Tokens already delivered to the client are real infrastructure
		// cost — bill them (ADR-030). Before this, a stream that broke
		// mid-flight skipped settle() entirely and everything already
		// streamed was free, with no pricing_missing flag to show it.
		partialCost := h.settle(p, providerName, model, upstream, lastUsage, table, requestpolicy.AdmissionFrom(req))
		requestpolicy.SettleBudget(req, partialCost, lastUsage, false)
		// …and count them, on the same usage settle() just billed (see
		// anthropicapi's twin: metering only the clean path left the token
		// counters below the billed spend for every interrupted stream).
		h.observeTokens(model, providerName, p.Team, lastUsage)
		h.auditCompletedPartial(req.Context(), p, model, upstream, usage, partialCost, tracing.TraceID(req.Context()))
		recordSpanSettled(req, prov.Name(), providerName, upstream, usage, partialCost, false, true) // committed (partial)
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, http.StatusOK, time.Since(start).Seconds(), ttft)
		return false
	}
	for ev, err := range seq {
		if err != nil {
			return partialFinish(err)
		}
		if ev == nil {
			continue
		}
		if h.converse {
			if len(ev.Raw) == 0 {
				return partialFinish(nil)
			}
			if _, err := w.Write(ev.Raw); err != nil {
				return partialFinish(err)
			}
			flusher.Flush()
			if ev.Chunk == nil {
				continue
			}
			if ttft == 0 && ev.Chunk.Type == "content_block_delta" {
				ttft = time.Since(start).Seconds()
				audit.MarkFirstToken(req.Context())
			}
			streamCompleted = streamCompleted || ev.Chunk.Type == "message_stop"
			streamFailed = streamFailed || ev.Chunk.Type == "error"
			lastUsage = schema.MergeUsage(lastUsage, ev.Chunk.Usage)
			if lastUsage != nil {
				usage = usageRef(lastUsage)
			}
			continue
		}
		if ev.Chunk == nil {
			continue
		}
		chunkJSON, err := json.Marshal(ev.Chunk)
		if err != nil {
			return partialFinish(err)
		}
		if ttft == 0 {
			ttft = time.Since(start).Seconds()
			audit.MarkFirstToken(req.Context())
		}
		if err := writeChunkFrame(w, enc, chunkJSON); err != nil {
			return partialFinish(err)
		}
		flusher.Flush()
		tap.ObserveChunk(ev.Chunk) // after the frame is written; reads, never mutates
		// FOLD every usage-bearing frame rather than overwriting (ADR-030) —
		// the InvokeModel passthrough preserves Anthropic's frame vocabulary,
		// so input and cache counts ride message_start's nested message.usage
		// while message_delta commonly carries output alone.
		if ev.Chunk.Message != nil && ev.Chunk.Message.Usage != nil {
			lastUsage = schema.MergeUsage(lastUsage, ev.Chunk.Message.Usage)
		}
		streamCompleted = streamCompleted || ev.Chunk.Type == "message_stop"
		streamFailed = streamFailed || ev.Chunk.Type == "error"
		if ev.Chunk.Usage != nil {
			lastUsage = schema.MergeUsage(lastUsage, ev.Chunk.Usage)
		}
		if lastUsage != nil {
			usage = usageRef(lastUsage)
		}
	}
	if h.converse && (!streamCompleted || streamFailed || lastUsage == nil) {
		return partialFinish(nil)
	}

	requestpolicy.EndStreamAttempt(req.Context(), streamCompleted && !streamFailed, nil)
	cost := h.settle(p, providerName, model, upstream, lastUsage, table, requestpolicy.AdmissionFrom(req))
	requestpolicy.SettleBudget(req, cost, lastUsage, streamCompleted && !streamFailed)
	if streamCompleted && !streamFailed && lastUsage != nil {
		requestpolicy.RecordSuccess(req)
	}
	h.observeTokens(model, providerName, p.Team, lastUsage)
	recID := ulid.New()
	var bodyRef string
	if h.bodies != nil {
		bodyRef = h.bodies.Capture(recID, p.Team, pr.RawBody, nil)
	}
	h.content.Export(req.Context(), requestpolicy.ContentRecord{RecordID: recID, Team: p.Team, Account: p.AccountSubject(), Ingress: h.protocol(),
		Model: model, Upstream: upstream, TraceID: tracing.TraceID(req.Context()), Request: pr.RawBody})
	if streamCompleted && !streamFailed {
		h.recordAutoMode(req.Context(), tap)
	}
	h.auditCompleted(req.Context(), recID, p, model, upstream, http.StatusOK, usage, cost, tracing.TraceID(req.Context()), bodyRef, pr.GuardrailID, pr.GuardrailVersion)
	recordSpanSettled(req, prov.Name(), providerName, upstream, usage, cost, true, false)
	h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, http.StatusOK, time.Since(start).Seconds(), ttft)
	return false
}

// recordAutoMode stores the tap's estimated Claude Code auto mode verdict
// before the terminal record is written, where audit.Finish stamps it
// (ADR-057), and counts an unparsed block call or server safeguard. Only
// successful responses reach it; the response bytes are never changed.
func (h *InvokeHandler) recordAutoMode(ctx context.Context, tap *clientctx.AutoModeTap) {
	ref, unparsed := tap.Result()
	if ref == nil {
		return
	}
	audit.SetAutoMode(ctx, ref)
	if unparsed {
		h.metrics.ObserveAutoModeUnparsed()
	}
}

// settle runs the Governor's post-call settlement. Cache writes are TTL-tiered
// via schema.Usage.CacheWriteTiers (ADR-030) — 1h writes cost 2x the input rate
// against 5m's 1.25x, so collapsing them under-bills.
func (h *InvokeHandler) settle(p keystore.Principal, providerName, model, upstream string, u *schema.Usage, table *pricing.Table, admission *governance.Admission) *audit.CostRef {
	if h.gov == nil || u == nil {
		return nil
	}
	pu := pricing.FromUsage(u)
	cost, missing := h.gov.Settle(subjectOf(p), keyPolicyOf(p), providerName, upstream, pu, table, admission)
	if h.usage != nil {
		// Attribute to the UPSTREAM model — the name pricing billed.
		h.usage.Record(p.Team, requestpolicy.TelemetrySubject(p), upstream, pu, cost)
	}
	return &audit.CostRef{
		AmountUSDMicros: cost,
		PricingMissing:  missing,
		PricingVersion:  governance.PricingVersionOf(table),
		ContextTier:     table.ContextTier(providerName, upstream, pu),
	}
}

// subjectOf maps a Principal to the governance package's Subject: the team, the
// virtual key, and the individual the key was issued to. Owner is what carries
// per-user budget enforcement (ADR-042 Phase 3) — governance skips the user
// lookup entirely when Subject.User is empty, so dropping it here would
// silently disable the feature rather than fail. Same
// deliberately-duplicated-per-package shape as keyPolicyOf below, and for the
// same reason: governance stays a leaf and does not import keystore.
func subjectOf(p keystore.Principal) governance.Subject {
	return governance.Subject{Team: p.Team, KeyID: p.KeyID, User: p.AccountSubject()}
}

func keyPolicyOf(p keystore.Principal) governance.KeyPolicy {
	return governance.KeyPolicy{
		RatePerMin: p.RPM, TokensPerMinute: p.TPM, BudgetMicrosPerMonth: p.BudgetUSDMicros,
		BudgetMicrosPerDay: p.BudgetUSDMicrosPerDay,
	}
}

// estimateTokens is the count endpoint's local estimate of an InvokeModel
// body, the same estimator the generation gate and PreCheck use.
func estimateTokens(raw []byte) int64 {
	return tokenest.Estimate("bedrock", raw)
}

// observeTokens mirrors settle()'s mapping, including the cache-write TTL split
// (ADR-030), so the metrics and the billed amount can't disagree.
func (h *InvokeHandler) observeTokens(model, provider, team string, u *schema.Usage) {
	if _, err := pricing.FromUsage(u).TotalTokens(); err != nil {
		return
	}
	if u == nil {
		return
	}
	if _, err := pricing.FromUsage(u).TotalTokens(); err != nil {
		return
	}
	write5m, write1h := u.CacheWriteTiers()
	h.metrics.ObserveTokenUsage("input", model, provider, team, deref(u.InputTokens))
	h.metrics.ObserveTokenUsage("output", model, provider, team, deref(u.OutputTokens))
	h.metrics.ObserveTokenUsage("cache_read", model, provider, team, deref(u.CacheReadInputTokens))
	h.metrics.ObserveTokenUsage("cache_write_5m", model, provider, team, write5m)
	h.metrics.ObserveTokenUsage("cache_write_1h", model, provider, team, write1h)
}

func copyUpstreamHeaders(dst http.Header, src http.Header) {
	for k, values := range src {
		switch http.CanonicalHeaderKey(k) {
		case "Content-Length", "Transfer-Encoding", "Connection":
			continue
		}
		for _, value := range values {
			dst.Add(k, value)
		}
	}
}

func (h *InvokeHandler) audit(ctx context.Context, p keystore.Principal, model, upstream string, outcome *audit.OutcomeRef, piiMasked bool, traceID string) {
	if h.aud == nil {
		return
	}
	rec := audit.Record{
		SchemaVersion: 1,
		Event:         "request_started",
		ID:            ulid.New(),
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		Principal:     requestpolicy.AuditPrincipal(p),
		Request: audit.RequestRef{
			Ingress: h.protocol(), ModelRequested: model, ModelResolved: upstream,
			Stream: h.streaming, PIIMasked: piiMasked, ModelSubstitutedFrom: audit.SubstitutedFrom(ctx), Routing: audit.RoutingFrom(ctx),
		},
		Outcome: outcome,
	}
	if traceID != "" {
		rec.TraceID = &traceID
	}
	audit.Finish(ctx, &rec)
	h.aud.Append(rec)
}

func (h *InvokeHandler) auditCompleted(ctx context.Context, id string, p keystore.Principal, model, upstream string, status int, usage *audit.UsageRef, cost *audit.CostRef, traceID, bodyRef, guardrailID, guardrailVersion string) {
	if h.aud == nil {
		return
	}
	rec := audit.Record{
		SchemaVersion: 1,
		Event:         "request_completed",
		ID:            id,
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		Principal:     requestpolicy.AuditPrincipal(p),
		Request: audit.RequestRef{
			Ingress: h.protocol(), ModelRequested: model, ModelResolved: upstream, Stream: h.streaming,
			ModelSubstitutedFrom: audit.SubstitutedFrom(ctx), Routing: audit.RoutingFrom(ctx),
		},
		Outcome: &audit.OutcomeRef{Status: status},
		Usage:   usage,
		Cost:    cost,
	}
	if traceID != "" {
		rec.TraceID = &traceID
	}
	if bodyRef != "" {
		rec.BodyRef = &bodyRef
	}
	if guardrailID != "" {
		rec.GuardrailID = &guardrailID
	}
	if guardrailVersion != "" {
		rec.GuardrailVersion = &guardrailVersion
	}
	audit.Finish(ctx, &rec)
	h.aud.Append(rec)
}

// auditCompletedPartial records a stream that broke mid-flight: status 200 was
// already sent to the client, but the response is partial (mirrors
// anthropicapi's helper of the same name).
func (h *InvokeHandler) auditCompletedPartial(ctx context.Context, p keystore.Principal, model, upstream string, usage *audit.UsageRef, cost *audit.CostRef, traceID string) {
	if h.aud == nil {
		return
	}
	rec := audit.Record{
		SchemaVersion: 1,
		Event:         "request_completed",
		ID:            ulid.New(),
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		Principal:     requestpolicy.AuditPrincipal(p),
		Request:       audit.RequestRef{Ingress: h.protocol(), ModelRequested: model, ModelResolved: upstream, Stream: h.streaming, ModelSubstitutedFrom: audit.SubstitutedFrom(ctx), Routing: audit.RoutingFrom(ctx)},
		Outcome:       &audit.OutcomeRef{Status: 200, Partial: true},
		Usage:         usage,
		Cost:          cost,
	}
	if traceID != "" {
		rec.TraceID = &traceID
	}
	audit.Finish(ctx, &rec)
	h.aud.Append(rec)
}

func recordSpanResponse(req *http.Request, system, upstream string, usage *audit.UsageRef, ok bool) {
	span := trace.SpanFromContext(req.Context())
	var input, output int64
	if usage != nil {
		input, output = usage.InputTokens, usage.OutputTokens
	}
	tracing.SetGenAIResponse(span, system, upstream, input, output)
	tracing.SetStatus(span, ok, "")
}

// partialSpanDesc is the fixed span-status description for an upstream-truncated
// stream — fixed because the underlying AWS SDK error string can carry an
// account id/ARN and a span export leaves the process.
const partialSpanDesc = "upstream stream interrupted"

// recordSpanSettled is recordSpanResponse for a response that reached
// settlement: cache tiers + settled µUSD cost, and a truncated stream marked
// both partial and errored (the wire status stayed 200, so the span is the only
// place a trace consumer sees the truncation). Mirrors anthropicapi.
func recordSpanSettled(req *http.Request, system, providerName, upstream string, usage *audit.UsageRef, cost *audit.CostRef, ok, partial bool) {
	span := trace.SpanFromContext(req.Context())
	var input, output, cacheRead, write5m, write1h int64
	if usage != nil {
		input, output = usage.InputTokens, usage.OutputTokens
		cacheRead = usage.CacheReadInputTokens
		write5m, write1h = usage.CacheCreation5mInputTokens, usage.CacheCreation1hInputTokens
	}
	tracing.SetGenAIResponse(span, system, upstream, input, output)
	tracing.SetUsageDetail(span, cacheRead, write5m, write1h)
	if cost != nil {
		requestpolicy.RecordCost(span, system, providerName, upstream, usage, cost, partial)
	}
	if partial {
		tracing.SetPartial(span)
		tracing.SetStatus(span, false, partialSpanDesc)
		return
	}
	tracing.SetStatus(span, ok, "")
}

// usageRef maps an observed schema.Usage to the audit UsageRef. Cache writes are
// recorded both as the total and as the 1.25x/2x TTL split, from the same
// CacheWriteTiers resolution settle() bills from — see anthropicapi's twin for
// why reading the flat field alone recorded a zero.
func usageRef(u *schema.Usage) *audit.UsageRef {
	if _, err := pricing.FromUsage(u).TotalTokens(); err != nil {
		return nil
	}
	return audit.UsageFrom(u)
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func maskBody(raw []byte, f filter.RequestFilter) ([]byte, int, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, 0, fmt.Errorf("maskBody: %w", err)
	}
	messagesRaw, ok := top["messages"]
	if !ok {
		// Titan (inputText) / Llama / Mistral (prompt) and every other
		// non-"messages" Bedrock body shape has nothing this walker can mask.
		// Returning it unmasked would silently forward a masking-enabled
		// team's PII with pii_masked=false (C8) — error instead, which each
		// caller already handles with its own correct posture: invoke 400s
		// (openaiapi's masked-team stance), count_tokens falls back to the
		// local estimate (never a non-200, and the upstream never sees the
		// unmasked body).
		return nil, 0, fmt.Errorf("maskBody: request shape has no messages array to mask")
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(messagesRaw, &messages); err != nil {
		return nil, 0, fmt.Errorf("maskBody messages: %w", err)
	}

	total := 0
	for i, messageRaw := range messages {
		var message map[string]json.RawMessage
		if err := json.Unmarshal(messageRaw, &message); err != nil {
			return nil, 0, fmt.Errorf("maskBody message[%d]: %w", i, err)
		}
		content, ok := message["content"]
		if !ok {
			continue
		}
		masked, n, err := maskContent(content, f)
		if err != nil {
			return nil, 0, err
		}
		if n > 0 {
			message["content"] = masked
			remarshaled, err := json.Marshal(message)
			if err != nil {
				return nil, 0, fmt.Errorf("maskBody remarshal message[%d]: %w", i, err)
			}
			messages[i] = remarshaled
			total += n
		}
	}
	if total == 0 {
		return raw, 0, nil
	}
	newMessages, err := json.Marshal(messages)
	if err != nil {
		return nil, 0, fmt.Errorf("maskBody remarshal messages: %w", err)
	}
	top["messages"] = newMessages
	out, err := json.Marshal(top)
	if err != nil {
		return nil, 0, fmt.Errorf("maskBody remarshal: %w", err)
	}
	return out, total, nil
}

func maskContent(content json.RawMessage, f filter.RequestFilter) (json.RawMessage, int, error) {
	var text string
	if err := json.Unmarshal(content, &text); err == nil {
		masked, n := f.Mask(text)
		if n == 0 {
			return content, 0, nil
		}
		body, err := json.Marshal(masked)
		return body, n, err
	}

	var blocks []json.RawMessage
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, 0, fmt.Errorf("maskContent: %w", err)
	}
	total := 0
	for i, blockRaw := range blocks {
		var block map[string]json.RawMessage
		if err := json.Unmarshal(blockRaw, &block); err != nil {
			return nil, 0, fmt.Errorf("maskContent block[%d]: %w", i, err)
		}
		var typ string
		_ = json.Unmarshal(block["type"], &typ)
		// Anthropic text blocks carry type "text"; Nova/Converse-shaped
		// bodies use {"text": "..."} with NO type field — previously skipped
		// silently, forwarding a masking-enabled team's PII unmasked (C8).
		// A typeless block that is not a text block either (e.g. {"toolUse":
		// {...}}) still falls through harmlessly: the block["text"] unmarshal
		// below errors on a missing key and continues, exactly as before.
		if typ != "" && typ != "text" {
			continue
		}
		var text string
		if err := json.Unmarshal(block["text"], &text); err != nil {
			continue
		}
		masked, n := f.Mask(text)
		if n == 0 {
			continue
		}
		maskedBody, err := json.Marshal(masked)
		if err != nil {
			return nil, 0, err
		}
		block["text"] = maskedBody
		remarshaled, err := json.Marshal(block)
		if err != nil {
			return nil, 0, err
		}
		blocks[i] = remarshaled
		total += n
	}
	if total == 0 {
		return content, 0, nil
	}
	out, err := json.Marshal(blocks)
	return out, total, err
}

// pricedTargets projects the resolved chain onto the (provider, upstream) pairs
// the request could be billed against — the same key pricing.CostUSDMicros
// uses — so the pricing guard checks exactly what settlement will look up.
func pricedTargets(chain []router.ChainTarget) []governance.PricedTarget {
	out := make([]governance.PricedTarget, 0, len(chain))
	for _, ct := range chain {
		out = append(out, governance.PricedTarget{Provider: ct.ProviderName, Upstream: ct.Upstream})
	}
	return out
}
