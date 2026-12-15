// Package anthropicapi implements the Anthropic-shaped ingress endpoints.
package anthropicapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/inferplane/inferplane/internal/audit"
	"github.com/inferplane/inferplane/internal/bodystore"
	"github.com/inferplane/inferplane/internal/clientctx"
	"github.com/inferplane/inferplane/internal/filter"
	"github.com/inferplane/inferplane/internal/governance"
	"github.com/inferplane/inferplane/internal/keystore"
	"github.com/inferplane/inferplane/internal/metrics"
	"github.com/inferplane/inferplane/internal/pricing"
	"github.com/inferplane/inferplane/internal/principal"
	"github.com/inferplane/inferplane/internal/router"
	"github.com/inferplane/inferplane/internal/sensitivity"
	"github.com/inferplane/inferplane/internal/server/requestpolicy"
	"github.com/inferplane/inferplane/internal/telemetry"
	"github.com/inferplane/inferplane/internal/tracing"
	"github.com/inferplane/inferplane/pkg/schema"
	"github.com/inferplane/inferplane/pkg/ulid"
	"github.com/inferplane/inferplane/providers"
	"go.opentelemetry.io/otel/trace"
)

const (
	ingressName      = "anthropic"
	maxModelsInError = 20
)

// rejectedModelLabel is the bounded sentinel used as the Prometheus `model`
// label on pre-resolution rejections (403 allow-list deny / 404 unknown model).
// At those points the model string is still attacker-controlled and has NOT been
// validated against config; recording it raw would let a client mint unbounded
// metric series (a cardinality DoS, §6.2 — team/model labels must come from
// config-declared values only). The requested model is still kept in the audit
// record, which is not a Prometheus label and carries no cardinality concern.
const rejectedModelLabel = "_rejected"

type MessagesHandler struct {
	r          *router.Router
	aud        *audit.Writer                                 // nil-safe: unit tests may omit
	gov        *governance.Governor                          // nil-safe: governance disabled when nil
	metrics    *metrics.Metrics                              // nil-safe: no-op when nil
	mask       *filter.Masking                               // nil-safe: masking off when nil (ADR-009)
	teamPolicy func(team string) (keystore.TeamRecord, bool) // nil-safe: no per-team overrides when nil (D6/D7, ADR-016 fresh-read pattern)
	bodies     *bodystore.Recorder                           // nil-safe: body capture off when nil (D4, ADR-018)
	content    requestpolicy.ContentExport                   // nil-safe: governed content export off when nil
	usage      *telemetry.Collector                          // nil-safe: usage telemetry off when nil (control-plane mode)
}

// SetMasking enables the PII masking filter for the configured teams (ADR-009).
// nil-safe: leaving it unset keeps the verbatim fast path with zero overhead.
func (h *MessagesHandler) SetMasking(m *filter.Masking) { h.mask = m }

// SetTeamPolicy installs a fresh-per-request team-record lookup (same
// ADR-016 posture as Governor.SetTeamLookup — no caching, no hot-reload
// trigger) used for per-team overrides that live on the team record but are
// NOT governance: today, the D6/ADR-019 guardrail override. D7/ADR-020's
// region-lock reuses this same setter rather than adding a second one.
func (h *MessagesHandler) SetTeamPolicy(fn func(team string) (keystore.TeamRecord, bool)) {
	h.teamPolicy = fn
}

// SetBodyRecorder enables opt-in request/response body capture (D4, ADR-018).
// nil-safe: leaving it unset keeps the zero-overhead fast path.
func (h *MessagesHandler) SetBodyRecorder(r *bodystore.Recorder) { h.bodies = r }

// SetContentExport enables governed egress content export (observability rules).
func (h *MessagesHandler) SetContentExport(f requestpolicy.ContentExport) { h.content = f }

// SetUsageCollector enables per-request usage telemetry (control-plane mode):
// every settle folds (team, owner, upstream model, usage, cost) into the
// collector's current window. nil-safe: unset keeps standalone behavior
// byte-identical.
func (h *MessagesHandler) SetUsageCollector(c *telemetry.Collector) { h.usage = c }

func NewMessagesHandler(r *router.Router) *MessagesHandler { return &MessagesHandler{r: r} }

func NewMessagesHandlerWithAudit(r *router.Router, aud *audit.Writer) *MessagesHandler {
	return &MessagesHandler{r: r, aud: aud}
}

// NewMessagesHandlerFull wires the governance pipeline (rate/quota/budget
// pre-check + cost settlement) alongside audit. gov may be nil to disable
// governance.
func NewMessagesHandlerFull(r *router.Router, aud *audit.Writer, gov *governance.Governor) *MessagesHandler {
	return &MessagesHandler{r: r, aud: aud, gov: gov}
}

// NewMessagesHandlerMetrics is NewMessagesHandlerFull plus the Prometheus
// metrics sink (request/token/duration/ttft/fallback). m may be nil (no-op).
func NewMessagesHandlerMetrics(r *router.Router, aud *audit.Writer, gov *governance.Governor, m *metrics.Metrics) *MessagesHandler {
	return &MessagesHandler{r: r, aud: aud, gov: gov, metrics: m}
}

func (h *MessagesHandler) availableModelsErrorSuffix(p keystore.Principal) string {
	names := h.r.AllModels()
	available := make([]string, 0, len(names))
	for _, name := range names {
		if h.r.Allows(p, name) {
			available = append(available, name)
		}
	}
	sort.Strings(available)
	if len(available) == 0 {
		return ". No models available for this key."
	}
	if len(available) > maxModelsInError {
		available = append(available[:maxModelsInError], "...")
	}
	return ". Available models: " + strings.Join(available, ", ")
}

func (h *MessagesHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			// An undeclared length over server.max_request_bytes gets the same
			// 413 as a declared one (server.maxBytesMiddleware).
			writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return
		}
		writeErr(w, 400, "invalid_request_error", "could not read request body")
		return
	}
	// Parse for routing/observation ONLY. RawBody is forwarded verbatim.
	var parsed schema.ChatRequest
	if err := json.Unmarshal(raw, &parsed); err != nil {
		writeErr(w, 400, "invalid_request_error", "malformed JSON")
		return
	}
	model, fallbackSource := h.r.ResolveModelSource(parsed.Model)
	if fallbackSource != "" {
		// Unconfigured/unrouted model substituted for a configured one
		// (model_fallbacks or the same-family default, live.State.FallbackFor)
		// BEFORE the allow-list check, so RBAC/audit/metrics/pricing below all
		// key off the model actually served — advertise it to the client and
		// keep the requested name in the audit routing evidence.
		w.Header().Set("x-inferplane-model-fallback", model)
		req = req.WithContext(audit.WithModelFallback(req.Context(), parsed.Model, model, fallbackSource))
		h.r.ObserveModelFallback(parsed.Model, model, fallbackSource)
	}
	// Tracing (ADR-011): join the client's trace (W3C traceparent), start ONE
	// server span owned across the whole request (incl. the fallback loop) and
	// end it exactly once via defer; no-op when tracing is off. The provider
	// system / response model / usage / terminal status are set later in the
	// serve methods via the span in the request context.
	tctx := tracing.Extract(req.Context(), req.Header)
	tctx, span := tracing.Start(tctx, "chat "+model)
	defer span.End()
	req = req.WithContext(tctx)
	tracing.SetGenAIRequest(span, model)
	traceID := tracing.TraceID(tctx)
	// M3 enforcement: require an authenticated principal and check the
	// per-key model allow-list BEFORE resolving/forwarding (§3.1, §5.1).
	p, ok := principal.From(req.Context())
	if !ok {
		tracing.SetStatus(span, false, "no principal")
		writeErr(w, 401, "authentication_error", "no principal")
		return
	}
	// ADR-041: budget-tier substitution runs AFTER model_fallbacks resolution
	// but BEFORE the RBAC check below, so Allows/audit/metrics/pricing all key
	// off the model actually served — same posture as the model_fallbacks
	// substitution above. SubstituteTier itself enforces "never widen, never
	// deny": it only fires when the ORIGINAL is already allowed and the
	// TARGET also passes RBAC, so the Allows check below is never bypassed,
	// only ever re-run against a (still fully RBAC'd) different model.
	requestedModel := model // resolved PRE-TIER model; raw client aliases/fallbacks are already handled
	if served, tierSubstituted := h.r.SubstituteTier(p, model); tierSubstituted {
		h.metrics.ObserveModelSubstitution(p.Team, model, served)
		req = req.WithContext(audit.WithSubstitutedFrom(req.Context(), model))
		model = served
		tracing.SetGenAIRequest(span, model)
		w.Header().Set("x-inferplane-substituted-model", model)
	}
	if !h.r.Allows(p, model) {
		// A deny is recorded as a started record carrying the 403 outcome.
		h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: 403, Error: audit.DenyModelNotAllowed.Ptr()}, false, traceID)
		// Pre-resolution reject: model is still attacker-controlled → sentinel label.
		h.metrics.ObserveRequest(ingressName, rejectedModelLabel, "", p.Team, 403, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, "model not allowed")
		writeErr(w, 403, "permission_error", "model not allowed for this key: "+model+h.availableModelsErrorSuffix(p))
		return
	}
	chain, st, err := h.r.ResolveChain(model)
	if err != nil {
		// Unknown model is recorded as a started record carrying the 404 outcome,
		// for consistency with the 403 allow-list deny above.
		h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: 404}, false, traceID)
		// Pre-resolution reject: model is still attacker-controlled → sentinel label.
		h.metrics.ObserveRequest(ingressName, rejectedModelLabel, "", p.Team, 404, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, "unknown model")
		writeErr(w, 404, "not_found_error", "unknown model: "+model+h.availableModelsErrorSuffix(p))
		return
	}
	// ResolveChain may have appended a cross-model fallback's targets (an
	// upstream "model not found" retry, D5) AFTER the allow-list check above
	// already ran against `model` alone — re-check those targets' model here
	// or a key allowed only `model` would silently reach the fallback model.
	chain = router.FilterModelAllowed(chain, func(m string) bool { return h.r.Allows(p, m) })
	// Team-record fresh lookup (D6/D7, ADR-016 pattern): one call reused below
	// both for the region filter and the guardrail override — a team with no
	// record is indistinguishable from a record with no overrides (zero value).
	var teamRec keystore.TeamRecord
	if h.teamPolicy != nil || p.TeamSnapshotLoaded {
		if rec, ok := requestpolicy.TeamSnapshot(p, h.teamPolicy); ok {
			teamRec = rec
		}
	}
	// Per-team region lock (D7, ADR-020): drop targets outside the team's
	// allowed regions BEFORE any billing/masking work. An unlabeled target is
	// always dropped for a restricted team (fail-closed — it cannot prove
	// residency). Defer an empty result until policy routing has considered
	// approved alternatives under the same region restriction.
	if len(teamRec.AllowedRegions) > 0 {
		chain = router.FilterRegions(chain, teamRec.AllowedRegions)
	}
	result, routeErr := h.r.RouteRequest(req.Context(), router.RequestRoutingInput{
		Principal: p, Protocol: "anthropic", RawBody: raw, RequestedModel: requestedModel,
		Model: model, Chain: chain, State: st, AllowedRegions: teamRec.AllowedRegions,
		SessionHint: requestpolicy.SessionHint(req),
		Redactor:    requestpolicy.CombinedRedactor(h.mask, p.Team),
	})
	req = requestpolicy.Observe(w, req, result, h.metrics)
	if routeErr != nil {
		// Legacy filtered-chain errors retain their established wire/audit shape.
		// The chain is NEVER restored, even when no policy was applicable.
		if !requestpolicy.Active(result.Decision) {
			if len(chain) == 0 && len(teamRec.AllowedRegions) > 0 {
				h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: 403, Error: audit.DenyRegionBlocked.Ptr()}, false, traceID)
				h.metrics.ObserveRequest(ingressName, rejectedModelLabel, "", p.Team, 403, time.Since(start).Seconds(), 0)
				tracing.SetStatus(span, false, "region blocked")
				writeErr(w, 403, "permission_error", "no allowed-region target for model: "+model)
				return
			}
		}
		reason := result.Decision.Reason
		h.audit(req.Context(), p, model, "", &audit.OutcomeRef{Status: http.StatusForbidden, Error: &reason}, false, traceID)
		h.metrics.ObserveRequest(ingressName, rejectedModelLabel, "", p.Team, http.StatusForbidden, time.Since(start).Seconds(), 0)
		tracing.SetStatus(span, false, reason)
		writeErr(w, http.StatusForbidden, "permission_error", routeErr.Error())
		return
	}
	model, chain, st = result.Model, result.Chain, result.State
	tracing.SetGenAIRequest(span, model)
	if result.MaskRequired {
		if len(result.SanitizedBody) == 0 || json.Unmarshal(result.SanitizedBody, &parsed) != nil {
			failed := "masking_failed"
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: 400, Error: &failed}, false, traceID)
			writeErr(w, 400, "invalid_request_error", "request could not be PII-masked")
			return
		}
		raw = result.SanitizedBody
	}

	// PII masking (ADR-009): for a masked team, mask request text BEFORE the
	// governance estimate and the upstream call. Masking updates BOTH RawBody and
	// the parsed request (the openai_compatible provider converts from Parsed, not
	// RawBody — masking only one would leak PII). FAIL CLOSED: a masker error
	// rejects the request; the unmasked body is never forwarded.
	piiMasked := result.Decision.Masked
	if h.mask.Enabled(p.Team) {
		var masked []byte
		var reparsed *schema.ChatRequest
		var n int
		var err error
		if h.mask.Control != nil {
			if !result.Decision.Masked {
				masked, err = sensitivity.NewRedactorWithMasker(h.mask.Filter).Redact(req.Context(), "anthropic", raw)
				if err == nil && !bytes.Equal(masked, raw) {
					reparsed = new(schema.ChatRequest)
					err = json.Unmarshal(masked, reparsed)
					n = 1 // changed body; not a detector count
				}
			}
		} else {
			masked, reparsed, n, err = legacyMask(raw, h.mask.Filter)
		}
		if err != nil {
			// Observe already ran after RouteRequest; nil metrics adds the
			// refusal's evidence without a second routing-decision count.
			result.Decision.Reason = "mask_failed"
			req = requestpolicy.Observe(w, req, result, nil)
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: 400, Error: &result.Decision.Reason}, false, traceID)
			h.metrics.ObserveRequest(ingressName, model, chain[0].ProviderName, p.Team, 400, time.Since(start).Seconds(), 0)
			tracing.SetStatus(span, false, "pii mask failed")
			writeErr(w, 400, "invalid_request_error", "request could not be PII-masked")
			return
		}
		if n > 0 {
			raw = masked
			parsed = *reparsed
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
	// Pricing table from the SAME generation we resolved on (ADR-006): a reload
	// between now and Settle must not bill at a different generation's rates.
	table := st.Pricing()
	// One content-aware estimate (internal/tokenest) of the final body serves
	// the context gate, every retry target's gate and the TPM PreCheck.
	est := estimateTokens(raw)
	// Context-window fast-fail: when the operator declared the model's window
	// (config models.<name>.context_window) and the estimate already exceeds
	// it, refuse with a message naming both numbers. Estimate-only, no
	// max_tokens added: adding output budget would false-reject borderline
	// VALID requests; anything borderline falls through to the upstream's
	// exact check, whose recognized overflow is mapped to the same recoverable
	// error (providers/bedrock/errors.go). Inline images count at their
	// nominal per-image cost, not as base64 text. Runs before PreCheck so a refused
	// request never charges the TPM estimate. Keep the Anthropic "prompt is too
	// long: N tokens > M" spelling: Claude Code uses it to recognize overflow
	// and size compaction. A generic 400 instead triggers model fallback with
	// the same oversized history. Skipped when every target's upstream is the
	// context authority (providers.ContextAuthority): the estimate can
	// overcount, and that upstream's exact verdict is already recoverable.
	if win := requestpolicy.LocalContextWindow(st, model, chain); win > 0 {
		if est > win {
			msg := fmt.Sprintf("prompt is too long: %d tokens > %d maximum (gateway estimate; model %s has a %d-token context window). Compact the conversation or reduce the input.", est, win, model, win)
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: http.StatusBadRequest}, false, traceID)
			h.metrics.ObserveRequest(ingressName, model, chain[0].ProviderName, p.Team, http.StatusBadRequest, time.Since(start).Seconds(), 0)
			tracing.SetStatus(span, false, "context window exceeded")
			writeErr(w, http.StatusBadRequest, "invalid_request_error", msg)
			return
		}
	}
	// Governance pre-check (rate/quota/budget) BEFORE the upstream call. A block
	// is recorded as a started record carrying the deny status.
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
		writeErr(w, dec.Status, govErrType(dec.Status), dec.Reason)
		return
	}
	if h.gov != nil {
		dec := h.gov.PreCheck(subjectOf(p), keyPolicyOf(p), est)
		if !dec.Allowed {
			audit.SetGovernance(req.Context(), dec.Governance)
			h.audit(req.Context(), p, model, chain[0].Upstream, &audit.OutcomeRef{Status: dec.Status, Error: dec.Code.Ptr()}, false, traceID)
			h.metrics.ObserveRequest(ingressName, model, chain[0].ProviderName, p.Team, dec.Status, time.Since(start).Seconds(), 0)
			tracing.SetStatus(span, false, "governance deny")
			writeErr(w, dec.Status, govErrType(dec.Status), dec.Reason)
			return
		}
		req = requestpolicy.WithAdmission(req, dec.Admission)
		defer dec.Admission.Close()
	}
	// request_started: the request passed auth + allow-list + governance and
	// resolved a target (the first in the priority chain).
	h.audit(req.Context(), p, model, chain[0].Upstream, nil, piiMasked, traceID)
	stream := parsed.Stream != nil && *parsed.Stream

	// Priority fallback chain (§4.5): try targets in order. A pre-TTFT failure
	// (Complete error, or Stream() error before the first event) falls back to
	// the next target, records the breaker result, and sets x-inferplane-fallback.
	// Once a stream yields its first event the response is committed — no fallback.
	for i, ct := range chain {
		// Revalidate the current target before reserving or dispatching:
		// a fallback model can have a smaller window than the first choice.
		if win := requestpolicy.LocalContextWindow(st, ct.Model, chain[i:i+1]); i > 0 && win > 0 && est > win {
			msg := fmt.Sprintf("prompt is too long: %d tokens > %d maximum (gateway estimate; model %s has a %d-token context window). Compact the conversation or reduce the input.", est, win, ct.Model, win)
			h.audit(req.Context(), p, ct.Model, ct.Upstream, &audit.OutcomeRef{Status: http.StatusBadRequest}, false, traceID)
			h.metrics.ObserveRequest(ingressName, ct.Model, ct.ProviderName, p.Team, http.StatusBadRequest, time.Since(start).Seconds(), 0)
			writeErr(w, http.StatusBadRequest, "invalid_request_error", msg)
			return
		}
		// Inject the trace context into a CLONE of the inbound headers per attempt
		// (ADR-011 gate): never mutate the shared req.Header or bleed across
		// attempts; the body is untouched (header-only — cache-safe §4.4).
		upHeaders := req.Header.Clone()
		tracing.Inject(req.Context(), upHeaders)
		pr := &providers.ProxyRequest{
			Model: ct.Model, Upstream: ct.Upstream, Parsed: &parsed,
			RawBody: raw, Headers: upHeaders, Stream: stream,
			IngressProtocol:  "anthropic",
			GuardrailID:      teamRec.GuardrailID,
			GuardrailVersion: teamRec.GuardrailVersion,
		}
		last := i == len(chain)-1
		// crossModelNext: the NEXT target (if any) serves a different model
		// than this one — a D5 model-level fallback boundary, not just a
		// different provider for the same model. Only across that boundary
		// does an upstream "model not found" become retriable.
		crossModelNext := !last && chain[i+1].Model != ct.Model
		if i > 0 {
			// We fell back to this target; advertise it to the client.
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
			writeErr(w, status, "insufficient_quota", "budget authority unavailable")
			return
		}
		defer finishBudget() // also retain authority if a provider panics
		attemptReq := reservedReq.WithContext(audit.WithRoutingAttempt(reservedReq.Context(), ct.Model, ct.ProviderName, ct.DataBoundary))
		attemptReq = requestpolicy.WithAffinityAttempt(attemptReq, h.r, result.AffinityToken, ct)
		audit.BeginAttempt(attemptReq.Context(), ct.ProviderName, ct.Model)
		var retriable bool
		if stream {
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
			return // committed (success, or terminal error on the last target)
		}
		// Pre-TTFT failure with a next target available → record + fall back.
		h.r.RecordResult(ct.ProviderName, ct.Identity, false)
		reason := "upstream_error"
		if crossModelNext {
			reason = "model_not_found"
		}
		h.metrics.ObserveFallback(ct.Model, ct.ProviderName, chain[i+1].ProviderName, reason)
	}
}

// isModelNotFound reports whether an upstream response looks like a
// "model not found" rejection rather than an unrelated client error.
// Generic Bedrock ValidationException also covers context/tool/schema errors.
func isModelNotFound(statusCode int, _ []byte) bool {
	return statusCode == 404
}

// errModelNotFound is Messages' own model-not-found rule for a failure error.
func errModelNotFound(err error) bool {
	var ue *providers.UpstreamError
	return errors.As(err, &ue) && isModelNotFound(ue.HTTPStatus(), ue.Body)
}

func retryMessagesError(err error, crossModelNext bool) bool {
	var upstream *providers.UpstreamError
	if errors.As(err, &upstream) {
		status := upstream.HTTPStatus()
		return status == 429 || status >= 500 || (crossModelNext && status == 404)
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// govErrType maps a governance deny status to the Anthropic error `type`.
func govErrType(status int) string {
	switch status {
	case 429:
		return "rate_limit_error"
	case 402:
		return "permission_error"
	default:
		return "api_error"
	}
}

// serveComplete proxies one non-streaming target. It returns retriable=true
// when the call failed pre-TTFT (transport error, an upstream 5xx/429, or —
// only when crossModelNext — a "model not found" response, D5) AND a next
// target exists (!last) — the caller then falls back. Otherwise it writes the
// response/error to the client and returns false (committed).
func (h *MessagesHandler) serveComplete(w http.ResponseWriter, req *http.Request, prov providers.Provider, pr *providers.ProxyRequest, p keystore.Principal, model, providerName, identity, upstream string, last, crossModelNext bool, start time.Time, table *pricing.Table) (retriable bool) {
	resp, err := prov.Complete(req.Context(), pr)
	if err != nil {
		if !last && retryMessagesError(err, crossModelNext) {
			requestpolicy.EndRetriedAttempt(req.Context(), err, 0, crossModelNext && errModelNotFound(err))
			return true // transport error → fall back
		}
		requestpolicy.EndAttemptOnError(req.Context(), err)
		// Tee a non-2xx upstream error verbatim (status/body) so the client
		// sees the real rate-limit/error response, not a fabricated one —
		// mirrors serveStream's tee below (parity fix: bedrock's non-streaming
		// path can return an UpstreamError just like its streaming path does).
		var ue *providers.UpstreamError
		if errors.As(err, &ue) {
			copyUpstreamHeaders(w.Header(), ue.Header)
			if w.Header().Get("Content-Type") == "" {
				w.Header().Set("Content-Type", "application/json")
			}
			st := ue.HTTPStatus()
			w.WriteHeader(st)
			w.Write(ue.Body)
			h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, st, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
			recordSpanResponse(req, prov.Name(), upstream, nil, false) // terminal
			h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, st, time.Since(start).Seconds(), 0)
			return false
		}
		writeErr(w, 502, "api_error", "upstream error")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, 502, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false) // terminal
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, 502, time.Since(start).Seconds(), 0)
		return false
	}
	// An upstream 5xx/429 is a retriable failure when a next target exists.
	// Crossing a model-level fallback boundary (D5) also retries a "model not
	// found" response — narrow on purpose: a plain 400 unrelated to the
	// requested model must stay a client error, never replayed elsewhere.
	if !last && (resp.StatusCode >= 500 || resp.StatusCode == 429 || (crossModelNext && isModelNotFound(resp.StatusCode, resp.RawBody))) {
		requestpolicy.EndRetriedAttempt(req.Context(), nil, resp.StatusCode, crossModelNext && isModelNotFound(resp.StatusCode, resp.RawBody))
		return true
	}
	// The provider exchange is over: close the attempt before writing to the
	// client, settlement and body capture so none count toward its duration.
	audit.EndOpenAttempt(req.Context(), requestpolicy.AttemptStatusForHTTP(resp.StatusCode), resp.StatusCode)
	if resp.Headers != nil {
		copyUpstreamHeaders(w.Header(), resp.Headers)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(resp.RawBody) // tee verbatim (incl. non-2xx error bodies)
	// A 2xx is a breaker success; a committed non-2xx on the last target is not
	// counted (it was teed as the client's real upstream error).
	if resp.StatusCode < 400 {
		h.r.RecordResult(providerName, identity, true)
		if resp.StatusCode/100 == 2 && resp.Parsed != nil && resp.Parsed.Usage != nil {
			requestpolicy.RecordSuccess(req)
		}
	}
	// resp.Parsed.Usage is the observation hook for M3 audit / M5 quota.
	var usage *audit.UsageRef
	var cost *audit.CostRef
	if resp.Parsed != nil {
		usage = usageRef(resp.Parsed.Usage)
		cost = h.settle(p, providerName, model, upstream, resp.Parsed.Usage, table, requestpolicy.AdmissionFrom(req))
		requestpolicy.SettleBudget(req, cost, resp.Parsed.Usage, resp.StatusCode/100 == 2)
		h.observeTokens(model, providerName, p.Team, resp.Parsed.Usage)
	}
	// Body capture (D4, ADR-018): copy-only, AFTER the response was already
	// written to the client above — provably off the response path. recID is
	// minted here (not inside auditCompleted) so the body row and the audit
	// record it's tagged with share the exact same ID.
	recID := ulid.New()
	var bodyRef string
	if h.bodies != nil && resp.StatusCode < 400 {
		bodyRef = h.bodies.Capture(recID, p.Team, pr.RawBody, resp.RawBody)
	}
	if resp.StatusCode < 400 {
		h.content.Export(req.Context(), requestpolicy.ContentRecord{RecordID: recID, Team: p.Team, Account: p.AccountSubject(), Ingress: "anthropic",
			Model: model, Upstream: upstream, TraceID: tracing.TraceID(req.Context()), Request: pr.RawBody, Response: resp.RawBody})
	}
	if resp.StatusCode/100 == 2 {
		tap := clientctx.AutoModeTapFor(req.Context(), pr.Parsed) // nil when auto mode evidence is off
		tap.ObserveResponse(resp.Parsed)
		h.recordAutoMode(req.Context(), tap)
	}
	h.auditCompleted(req.Context(), recID, p, model, upstream, resp.StatusCode, usage, cost, tracing.TraceID(req.Context()), bodyRef, pr.GuardrailID, pr.GuardrailVersion)
	recordSpanSettled(req, prov.Name(), providerName, upstream, usage, cost, resp.StatusCode < 400, false)
	h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, resp.StatusCode, time.Since(start).Seconds(), 0)
	return false
}

// serveStream proxies one streaming target. Fallback is PRE-TTFT ONLY: if
// Stream() returns an error before any event is yielded AND a next target exists
// (!last), transport failures, 5xx/429 or cross-model 404 can fall back.
// Validation and other client errors are terminal. Once the first event is teed the
// response is committed; a mid-stream error terminates the stream (no
// fallback). Returns false in all committed cases.
func (h *MessagesHandler) serveStream(w http.ResponseWriter, req *http.Request, prov providers.Provider, pr *providers.ProxyRequest, p keystore.Principal, model, providerName, identity, upstream string, last, crossModelNext bool, start time.Time, table *pricing.Table) (retriable bool) {
	seq, err := prov.Stream(req.Context(), pr)
	if err != nil {
		if !last && retryMessagesError(err, crossModelNext) {
			requestpolicy.EndRetriedAttempt(req.Context(), err, 0, crossModelNext && errModelNotFound(err))
			return true // pre-TTFT failure → fall back
		}
		requestpolicy.EndAttemptOnError(req.Context(), err)
		// Tee a non-2xx upstream error verbatim (status/body) so the client
		// sees Anthropic's real rate-limit/error response, not a fabricated one.
		var ue *providers.UpstreamError
		if errors.As(err, &ue) {
			copyUpstreamHeaders(w.Header(), ue.Header)
			if w.Header().Get("Content-Type") == "" {
				w.Header().Set("Content-Type", "application/json")
			}
			st := ue.HTTPStatus()
			w.WriteHeader(st)
			w.Write(ue.Body)
			h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, st, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
			recordSpanResponse(req, prov.Name(), upstream, nil, false) // terminal
			h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, st, time.Since(start).Seconds(), 0)
			return false
		}
		writeErr(w, 502, "api_error", "upstream stream error")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, 502, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false) // terminal
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, 502, time.Since(start).Seconds(), 0)
		return false
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		audit.EndOpenAttempt(req.Context(), audit.AttemptUpstreamError, 0)
		writeErr(w, 500, "api_error", "streaming unsupported")
		h.auditCompleted(req.Context(), ulid.New(), p, model, upstream, 500, nil, nil, tracing.TraceID(req.Context()), "", pr.GuardrailID, pr.GuardrailVersion)
		recordSpanResponse(req, prov.Name(), upstream, nil, false) // terminal
		h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, 500, time.Since(start).Seconds(), 0)
		return false
	}
	// Stream() succeeded → the target is healthy (breaker success, post-TTFT).
	h.r.RecordResult(providerName, identity, true)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	var usage *audit.UsageRef
	var lastUsage *schema.Usage
	var ttft float64
	var streamCompleted, streamFailed bool
	tap := clientctx.AutoModeTapFor(req.Context(), pr.Parsed) // nil when auto mode evidence is off
	for ev, err := range seq {
		if err != nil {
			// upstream broke mid-stream: the 200 is already committed, so the
			// failure surfaces as an SSE error event rather than a silently
			// truncated stream (H4 gate finding). The error detail is logged
			// server-side only — an AWS SDK error string can carry an account
			// id/ARN (same principle providers/bedrock/errors.go applies) — and
			// never echoed to the client.
			requestpolicy.EndStreamAttempt(req.Context(), false, err)
			log.Printf("anthropicapi: stream interrupted (model=%s upstream=%s provider=%s): %v", model, upstream, providerName, err)
			writeStreamErrorEvent(w)
			flusher.Flush()
			// Tokens already delivered to the client are real infrastructure
			// cost — bill them (ADR-030). Before this, a stream that broke
			// mid-flight skipped settle() entirely and everything already
			// streamed was free, with no pricing_missing flag to show it.
			partialCost := h.settle(p, providerName, model, upstream, lastUsage, table, requestpolicy.AdmissionFrom(req))
			requestpolicy.SettleBudget(req, partialCost, lastUsage, false)
			// …and count them, on the same usage settle() just billed. Metering
			// only the clean path left gen_ai_client_token_usage_total below the
			// budget spend, the audit ledger, and the usage windows for every
			// interrupted stream.
			h.observeTokens(model, providerName, p.Team, lastUsage)
			h.auditCompletedPartial(req.Context(), p, model, upstream, usage, partialCost, tracing.TraceID(req.Context()))
			recordSpanSettled(req, prov.Name(), providerName, upstream, usage, partialCost, false, true) // committed (partial)
			h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, 200, time.Since(start).Seconds(), ttft)
			return false
		}
		if ttft == 0 {
			ttft = time.Since(start).Seconds() // first streamed event = time to first token
			audit.MarkFirstToken(req.Context())
		}
		w.Write(ev.Raw) // tee original bytes verbatim
		flusher.Flush()
		// Settlement observation: FOLD every usage-bearing frame, never
		// overwrite (ADR-030). Anthropic splits the counts across two frames —
		// message_start carries input + cache_read + cache_creation nested
		// under message.usage, while message_delta commonly carries
		// output_tokens alone. Reading only the top-level usage of the last
		// frame billed streaming requests for output tokens only.
		if ev.Chunk != nil {
			streamCompleted = streamCompleted || ev.Chunk.Type == "message_stop"
			streamFailed = streamFailed || ev.Chunk.Type == "error"
			if ev.Chunk.Message != nil && ev.Chunk.Message.Usage != nil {
				lastUsage = schema.MergeUsage(lastUsage, ev.Chunk.Message.Usage)
			}
			if ev.Chunk.Usage != nil {
				lastUsage = schema.MergeUsage(lastUsage, ev.Chunk.Usage)
			}
			usage = usageRef(lastUsage)
			tap.ObserveChunk(ev.Chunk) // after the verbatim tee; reads, never mutates
		}
	}
	requestpolicy.EndStreamAttempt(req.Context(), streamCompleted && !streamFailed, nil)
	cost := h.settle(p, providerName, model, upstream, lastUsage, table, requestpolicy.AdmissionFrom(req))
	requestpolicy.SettleBudget(req, cost, lastUsage, streamCompleted && !streamFailed)
	if streamCompleted && !streamFailed && lastUsage != nil {
		requestpolicy.RecordSuccess(req)
	}
	h.observeTokens(model, providerName, p.Team, lastUsage)
	// Body capture (D4, ADR-018): REQUEST ONLY for streams — a streaming
	// response exists only as per-event ev.Raw, never buffered as a whole
	// (buffering would break the streaming memory posture), so there is no
	// resp bytes to capture here (§4.7's stated streaming limitation).
	recID := ulid.New()
	var bodyRef string
	if h.bodies != nil {
		bodyRef = h.bodies.Capture(recID, p.Team, pr.RawBody, nil)
	}
	h.content.Export(req.Context(), requestpolicy.ContentRecord{RecordID: recID, Team: p.Team, Account: p.AccountSubject(), Ingress: "anthropic",
		Model: model, Upstream: upstream, TraceID: tracing.TraceID(req.Context()), Request: pr.RawBody})
	if streamCompleted && !streamFailed {
		h.recordAutoMode(req.Context(), tap)
	}
	h.auditCompleted(req.Context(), recID, p, model, upstream, 200, usage, cost, tracing.TraceID(req.Context()), bodyRef, pr.GuardrailID, pr.GuardrailVersion)
	recordSpanSettled(req, prov.Name(), providerName, upstream, usage, cost, true, false) // committed stream success
	h.metrics.ObserveRequest(ingressName, model, providerName, p.Team, 200, time.Since(start).Seconds(), ttft)
	return false
}

// recordAutoMode stores the tap's estimated Claude Code auto mode verdict
// before the terminal record is written, where audit.Finish stamps it
// (ADR-057), and counts an unparsed block call or server safeguard. Only
// successful responses reach it; the response bytes are never changed.
func (h *MessagesHandler) recordAutoMode(ctx context.Context, tap *clientctx.AutoModeTap) {
	ref, unparsed := tap.Result()
	if ref == nil {
		return
	}
	audit.SetAutoMode(ctx, ref)
	if unparsed {
		h.metrics.ObserveAutoModeUnparsed()
	}
}

// settle maps the observed schema.Usage to pricing.Usage and runs the
// Governor's post-call settlement (quota debit + cost + budget debit), returning
// the audit CostRef. nil when governance is disabled or there is no usage.
//
// Cache writes are TTL-tiered (1h costs 2x the input rate, 5m costs 1.25x), so
// the two tiers are resolved separately via schema.Usage.CacheWriteTiers rather
// than collapsed into the cheaper one (ADR-030 — the collapse under-billed 1h
// writes by ~40%).
func (h *MessagesHandler) settle(p keystore.Principal, providerName, model, upstream string, u *schema.Usage, table *pricing.Table, admission *governance.Admission) *audit.CostRef {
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

// keyPolicyOf maps a Principal's optional per-key budget/TPM/RPM (§8 D2) to
// the governance package's KeyPolicy; governance stays a leaf and does not
// import keystore.
func keyPolicyOf(p keystore.Principal) governance.KeyPolicy {
	return governance.KeyPolicy{RatePerMin: p.RPM, TokensPerMinute: p.TPM, BudgetMicrosPerMonth: p.BudgetUSDMicros, BudgetMicrosPerDay: p.BudgetUSDMicrosPerDay}
}

// observeTokens records the per-type token usage counters for one settled
// request. Mirrors the settle() mapping, including the cache-write TTL split
// (ADR-030) so the metrics and the billed amount can't disagree. The provider
// arg is the CONFIG provider name (pricing/metrics key), matching the request
// metric labels. No-op when usage is nil or metrics is nil.
func (h *MessagesHandler) observeTokens(model, provider, team string, u *schema.Usage) {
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

// copyUpstreamHeaders tees upstream response headers to the client, skipping
// hop-by-hop headers Go manages itself. Preserves request-id and
// anthropic-ratelimit-*/retry-after so the client keeps its backoff signal.
func copyUpstreamHeaders(dst http.Header, src http.Header) {
	for k, vs := range src {
		switch http.CanonicalHeaderKey(k) {
		case "Content-Length", "Transfer-Encoding", "Connection":
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// audit emits a request_started record. A nil outcome is the normal "request
// admitted" case; a non-nil outcome (e.g. 403) records a denied request as a
// started record carrying that outcome (no completed record follows). No-op
// when the handler has no audit writer (unit tests).
func (h *MessagesHandler) audit(ctx context.Context, p keystore.Principal, model, upstream string, outcome *audit.OutcomeRef, piiMasked bool, traceID string) {
	if h.aud == nil {
		return
	}
	rec := audit.Record{
		SchemaVersion: 1,
		Event:         "request_started",
		ID:            ulid.New(),
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		Principal:     requestpolicy.AuditPrincipal(p),
		Request:       audit.RequestRef{Ingress: "anthropic", ModelRequested: model, ModelResolved: upstream, PIIMasked: piiMasked, ModelSubstitutedFrom: audit.SubstitutedFrom(ctx), Routing: audit.RoutingFrom(ctx)},
		Outcome:       outcome,
	}
	if traceID != "" {
		rec.TraceID = &traceID
	}
	audit.Finish(ctx, &rec)
	h.aud.Append(rec)
}

// auditCompleted emits a request_completed record with the final status and
// observed usage. id is the record's ULID — minted by the caller (rather than
// here) so a body capture (D4, ADR-018), which must be tagged with this exact
// ID, can happen BEFORE the record is built. bodyRef is "" when body logging
// is off or nothing was captured for this request. No-op without an audit
// writer.
func (h *MessagesHandler) auditCompleted(ctx context.Context, id string, p keystore.Principal, model, upstream string, status int, usage *audit.UsageRef, cost *audit.CostRef, traceID, bodyRef, guardrailID, guardrailVersion string) {
	if h.aud == nil {
		return
	}
	rec := audit.Record{
		SchemaVersion: 1,
		Event:         "request_completed",
		ID:            id,
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		Principal:     requestpolicy.AuditPrincipal(p),
		Request:       audit.RequestRef{Ingress: "anthropic", ModelRequested: model, ModelResolved: upstream, ModelSubstitutedFrom: audit.SubstitutedFrom(ctx), Routing: audit.RoutingFrom(ctx)},
		Outcome:       &audit.OutcomeRef{Status: status},
		Usage:         usage,
		Cost:          cost,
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
// already sent to the client, but the response is partial.
func (h *MessagesHandler) auditCompletedPartial(ctx context.Context, p keystore.Principal, model, upstream string, usage *audit.UsageRef, cost *audit.CostRef, traceID string) {
	if h.aud == nil {
		return
	}
	rec := audit.Record{
		SchemaVersion: 1,
		Event:         "request_completed",
		ID:            ulid.New(),
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		Principal:     requestpolicy.AuditPrincipal(p),
		Request:       audit.RequestRef{Ingress: "anthropic", ModelRequested: model, ModelResolved: upstream, ModelSubstitutedFrom: audit.SubstitutedFrom(ctx), Routing: audit.RoutingFrom(ctx)},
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

// recordSpanResponse sets the response-side GenAI attributes + terminal status on
// the request span (from req's context). ok=false marks the span errored —
// callers pass false ONLY on a terminal (non-retriable) outcome, so a request
// that recovers via fallback is not left red (ADR-011 gate). No-op span when off.
func recordSpanResponse(req *http.Request, system, upstream string, usage *audit.UsageRef, ok bool) {
	span := trace.SpanFromContext(req.Context())
	var in, out int64
	if usage != nil {
		in, out = usage.InputTokens, usage.OutputTokens
	}
	tracing.SetGenAIResponse(span, system, upstream, in, out)
	tracing.SetStatus(span, ok, "")
}

// partialSpanDesc is the fixed span-status description for a stream the upstream
// truncated. Fixed on purpose: the underlying error string can carry an account
// id/ARN (same principle as the client-facing error frame), and a span export
// leaves the process.
const partialSpanDesc = "upstream stream interrupted"

// recordSpanSettled is recordSpanResponse for a response that reached
// settlement: it adds the cache tiers and the settled µUSD cost, and marks a
// truncated stream both partial and errored. The wire status stays 200 for a
// partial (it was committed before the break), so the span is the only place a
// trace consumer can see the truncation. Callers with no settlement (a terminal
// pre-commit failure) keep using recordSpanResponse.
func recordSpanSettled(req *http.Request, system, providerName, upstream string, usage *audit.UsageRef, cost *audit.CostRef, ok, partial bool) {
	span := trace.SpanFromContext(req.Context())
	var in, out, cacheRead, write5m, write1h int64
	if usage != nil {
		in, out = usage.InputTokens, usage.OutputTokens
		cacheRead = usage.CacheReadInputTokens
		write5m, write1h = usage.CacheCreation5mInputTokens, usage.CacheCreation1hInputTokens
	}
	tracing.SetGenAIResponse(span, system, upstream, in, out)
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

// usageRef maps an observed schema.Usage to the audit UsageRef, dereferencing
// the *int64 token fields nil-safe (a missing upstream key counts as 0).
//
// Cache writes are recorded BOTH ways, from the same CacheWriteTiers resolution
// settle() bills from: the flat field carries the total (what existing readers
// consume) and the two tier fields carry the 1.25x/2x split. Reading only
// u.CacheCreationInputTokens wrote a zero whenever the upstream sent the tiers
// under cache_creation and omitted the flat total — which is Anthropic's
// standard shape, so the audit record showed no cache write on a request that
// was billed for one.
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

func writeErr(w http.ResponseWriter, status int, errType, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errType, "message": msg},
	})
}

// writeStreamErrorEvent emits an Anthropic SSE `error` event on a stream whose
// 200 status is already committed (mid-stream upstream failure) — mirroring
// bedrockapi's exception-frame partialFinish path so a client sees a real
// error instead of a silently truncated stream. The message is a fixed,
// generic string; the real error goes to the server log only (see caller).
func writeStreamErrorEvent(w http.ResponseWriter) {
	io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream stream interrupted\"}}\n\n")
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
