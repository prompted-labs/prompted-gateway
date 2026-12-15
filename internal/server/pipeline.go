package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/prompted-labs/prompted-gateway/internal/envelope"
	"github.com/prompted-labs/prompted-gateway/internal/models"
	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/translate"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// routeHeader names the route a Messages request was served on: <kind>/<upstream
// model>. It is set as soon as Resolve succeeds, so it is present on
// every Messages response that has a route, error answers included.
const routeHeader = "x-prompted-gateway-route"

// tokenCountHeader discloses that count_tokens is a gateway-side estimate.
const tokenCountHeader = "x-prompted-gateway-token-count"

// protocolOf names the protocol the gateway speaks to an upstream kind, for the
// request record's `upstream_protocol`.
func protocolOf(kind upstream.Kind) string {
	switch kind {
	case upstream.KindOllama:
		return observability.ProtocolAnthropicMessages
	case upstream.KindChatGPT:
		return observability.ProtocolResponses
	}
	return ""
}

// routeFor resolves the requested model name, records the route on the request
// record, runs the route authorization stage and sets the route header (when
// setHeader). On any refusal it has already written the typed error and returns
// ok=false. No upstream is contacted on any of these paths.
func (s *Server) routeFor(w http.ResponseWriter, r *http.Request, requested string, setHeader bool) (upstream.Route, bool) {
	ctx := r.Context()
	acc := observability.AccumulatorFrom(ctx)
	acc.SetRequestedModel(requested)

	res, rerr := models.Resolve(requested, s.table)
	if rerr != nil {
		acc.SetError(string(rerr.Type), observability.ErrorClass(rerr.Class))
		if res.Outcome == models.OutcomeUnknown {
			// The unknown-name WARN is capped; the request record carries the count
			// the cap suppressed.
			acc.SetUnknownNamesUntracked(s.unknownNames.Note(ctx, s.logger, requested, s.aliasFile()))
		}
		upstream.WriteHTTP(w, rerr)
		return upstream.Route{}, false
	}
	route := res.Route
	route.Egress = s.egressOf(route.Kind, route.Model)
	acc.SetRoute(route.Kind.String(), route.Model, route.Via.String(), string(route.Egress))
	acc.SetUpstreamProtocol(protocolOf(route.Kind))
	if setHeader {
		w.Header().Set(routeHeader, route.Kind.String()+"/"+route.Model)
	}

	if s.cfg.AuthorizeRoute != nil {
		if aerr := s.cfg.AuthorizeRoute(r, route); aerr != nil {
			acc.SetError(string(aerr.Type), observability.ErrorClass(aerr.Class))
			upstream.WriteHTTP(w, aerr)
			return upstream.Route{}, false
		}
	}
	return route, true
}

// handleCountTokens serves the count_tokens estimate The pipeline is the
// Messages pipeline up to and including route authorization, with no upstream
// call after it: the answer is a gateway-side estimate, disclosed by the
// x-prompted-gateway-token-count header. `?beta=true` and any other query are
// ignored (and never logged).
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if !validateAnthropicVersion(w, r) {
		return
	}
	body, ok := readBody(w, r, maxMessagesBodyBytes, s.messagesDeadline())
	if !ok {
		return
	}
	req, err := translate.ParseRequest(body, translate.AllowMissingMaxTokens())
	if err != nil {
		observability.AccumulatorFrom(r.Context()).SetRequestedModel(extractModel(body))
		envelope.WriteErrorErr(w, err)
		return
	}
	route, ok := s.routeFor(w, r, req.RequestedModel, false)
	if !ok {
		return
	}
	n, err := s.estimator.Estimate(route.Model, body)
	if err != nil {
		upstream.WriteHTTP(w, internalError())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(tokenCountHeader, "estimate")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": n})
}

// handleMessages runs the Messages pipeline: authn (withAuth) -> body cap ->
// parse -> Resolve -> route authorization -> Open, then the streamed relay or the
// non-streamed assembly. Every upstream-specific rule lives behind the
// upstream.Upstream seam; nothing here knows which adapter serves the route.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acc := observability.AccumulatorFrom(ctx)
	if !validateAnthropicVersion(w, r) {
		return
	}
	body, ok := readBody(w, r, maxMessagesBodyBytes, s.messagesDeadline())
	if !ok {
		return
	}
	req, err := translate.ParseRequest(body)
	if err != nil {
		acc.SetRequestedModel(extractModel(body))
		envelope.WriteErrorErr(w, err)
		return
	}
	route, ok := s.routeFor(w, r, req.RequestedModel, true)
	if !ok {
		return
	}
	up, ok := s.upstreams[route.Kind]
	if !ok {
		e := upstream.NewError(upstream.MsgUpstreamNotEnabled)
		acc.SetError(string(e.Type), observability.ErrorClass(e.Class))
		upstream.WriteHTTP(w, e)
		return
	}

	req.Route = route
	req.RequestID = observability.CorrelationID(ctx)
	// Honest gateway-side input-token estimate, never a claimed upstream count.
	req.InputTokensEstimate, _ = s.estimator.Estimate(route.Model, body)

	at := &attempt{s: s, ctx: ctx, route: route, start: time.Now()}
	defer at.emit()
	if req.Stream {
		s.streamMessages(w, r, up, req, at)
		return
	}
	s.jsonMessages(w, r, up, req, at)
}

// attempt is one upstream attempt as the request record sees it: it takes the
// upstream timings and writes the `upstream_call` record exactly once.
type attempt struct {
	s     *Server
	ctx   context.Context
	route upstream.Route
	start time.Time

	mu     sync.Mutex
	opened bool
	ttfb   int64 // ms from start to Open returning (the read-ahead substantive event), or NotReported
	class  observability.ErrorClass
	status int
	done   bool

	// Attempt accounting. notSent
	// is a refusal before any request was handed to the transport round trip: no
	// upstream_call record and upstream_attempts stays 0. attempts is the number
	// of round trips the adapter made for this Open (1 unless the adapter noted
	// more, as the ChatGPT store's 401 re-read does); starts are when each began.
	notSent  bool
	attempts int
	starts   []time.Time
}

func (a *attempt) openDone(err error, sink *upstream.Attempts) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := sink.Count()
	switch {
	case err != nil && upstream.IsNotSent(err):
		a.notSent, n = true, 0
	case n == 0:
		n = 1 // an adapter that does not report makes one round trip per Open
	}
	a.attempts = n
	for _, at := range sink.All() {
		a.starts = append(a.starts, at.Start)
	}
	if err != nil {
		a.status, a.ttfb = observability.NotReported, observability.NotReported
		return
	}
	a.opened, a.status, a.ttfb = true, http.StatusOK, time.Since(a.start).Milliseconds()
}

func (a *attempt) setClass(c observability.ErrorClass) {
	a.mu.Lock()
	a.class = c
	a.mu.Unlock()
}

// emit writes the `upstream_call` record, once.
func (a *attempt) emit() {
	a.mu.Lock()
	if a.done {
		a.mu.Unlock()
		return
	}
	a.done = true
	if a.notSent {
		// Refused before any request was handed to the round trip: there was no
		// upstream call to record. The request record keeps the error class, the
		// route and the outcome; its attempt, status and timing fields stay at
		// their not-reported values.
		a.mu.Unlock()
		return
	}
	superseded := a.superseded()
	c := observability.UpstreamCall{
		RouteUpstream:    a.route.Kind.String(),
		RouteModel:       a.route.Model,
		UpstreamProtocol: protocolOf(a.route.Kind),
		Status:           a.status,
		TTFBMs:           a.ttfb,
		DurationMs:       time.Since(a.start).Milliseconds(),
		Class:            a.class,
	}
	if !a.opened && a.status == 0 {
		// Open never returned (the request was abandoned first).
		c.Status, c.TTFBMs = observability.NotReported, observability.NotReported
	}
	a.mu.Unlock()
	if c.Class == "" {
		c.Class = observability.ClassNone
	}
	for _, sc := range superseded {
		observability.EmitUpstreamCall(a.ctx, a.s.logger, sc)
	}
	observability.EmitUpstreamCall(a.ctx, a.s.logger, c)
}

// superseded builds the records of every attempt before the last. An adapter notes
// a further attempt only after the previous one was rejected with a 401 and the
// store's re-read rule released a retry, so each earlier attempt is recorded with
// status 401, no first byte, a duration up to the next attempt's start, and the
// expired-store class. The caller holds a.mu.
func (a *attempt) superseded() []observability.UpstreamCall {
	var out []observability.UpstreamCall
	for i := 0; i+1 < a.attempts && i+1 < len(a.starts); i++ {
		out = append(out, observability.UpstreamCall{
			RouteUpstream:    a.route.Kind.String(),
			RouteModel:       a.route.Model,
			UpstreamProtocol: protocolOf(a.route.Kind),
			Attempt:          i + 1,
			Status:           http.StatusUnauthorized,
			TTFBMs:           observability.NotReported,
			DurationMs:       a.starts[i+1].Sub(a.starts[i]).Milliseconds(),
			Class:            observability.ErrorClass(upstream.ClassStoreExpired),
		})
	}
	return out
}

// open calls the adapter and records how the call went.
func (a *attempt) open(ctx context.Context, up upstream.Upstream, req *upstream.Request) (stream.Source, error) {
	octx, sink := upstream.WithAttempts(ctx)
	src, err := up.Open(octx, req)
	a.openDone(err, sink)
	return src, err
}

// typed maps any error the seam can return to the typed error a client sees. A
// Go error string never reaches a client.
func typed(err error) *upstream.Error {
	if ue, ok := upstream.AsError(err); ok {
		return ue
	}
	var pe *stream.ProtocolError
	var te *stream.TruncatedError
	switch {
	case errors.As(err, &pe):
		return upstream.NewError(upstream.MsgUpstreamProtocol)
	case errors.As(err, &te):
		return upstream.NewError(upstream.MsgUpstreamTruncated)
	}
	return internalError()
}

// failClass is the `error_class` of a failed attempt: a cancelled request context
// is the client's or the shutdown's, not the upstream's.
func failClass(ctx context.Context, ue *upstream.Error) observability.ErrorClass {
	if cc, ok := observability.CancelClass(ctx); ok {
		return cc
	}
	return observability.ErrorClass(ue.Class)
}

// refuse renders a pre-commit failure as the HTTP error and records it.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, at *attempt, err error) {
	ctx := r.Context()
	ue := typed(err)
	class := failClass(ctx, ue)
	at.setClass(class)
	observability.AccumulatorFrom(ctx).SetError(string(ue.Type), class)
	upstream.WriteHTTP(w, ue)
}

// shutdownContext is the context whose cancellation marks a server shutdown.
func (s *Server) shutdownContext() context.Context {
	if s.cfg.BaseContext != nil {
		return s.cfg.BaseContext
	}
	return context.Background()
}

// streamMessages serves a streamed request through the relay. The commit
// deadline and the idle pings exist only here.
func (s *Server) streamMessages(w http.ResponseWriter, r *http.Request, up upstream.Upstream, req *upstream.Request, at *attempt) {
	ctx := r.Context()
	acc := observability.AccumulatorFrom(ctx)
	acc.SetStream(true)
	if rr, ok := w.(*observability.ResponseRecorder); ok {
		// The first content block is the first substantive event; message_start and
		// ping are the commit, not content.
		rr.WatchSubstantive("event: content_block_start")
	}
	opts := []stream.RelayOption{
		stream.WithRelayModel(req.RequestedModel),
		stream.WithRelayMessageID(envelope.NewID()),
		stream.WithRelayInputTokens(req.InputTokensEstimate),
		stream.WithRelayErrorEnvelope(envelope.StreamErrorEnvelope),
		stream.WithShutdownContext(s.shutdownContext()),
	}
	if s.cfg.CommitDeadline > 0 {
		opts = append(opts, stream.WithCommitDeadline(s.cfg.CommitDeadline))
	} else {
		opts = append(opts, stream.WithCommitDeadline(stream.DefaultCommitDeadline))
	}
	if s.cfg.PingInterval > 0 {
		opts = append(opts, stream.WithPingInterval(s.cfg.PingInterval))
	}
	if s.cfg.relayClock != nil {
		opts = append(opts, stream.WithRelayClock(s.cfg.relayClock))
	}
	relay := stream.NewRelay(opts...)
	res, err := relay.Serve(ctx, w, func(c context.Context) (stream.Source, error) {
		return at.open(c, up, req)
	})

	if !res.Committed {
		if errors.Is(err, stream.ErrNotFlushable) {
			acc.SetStream(false)
		}
		if err == nil {
			err = &stream.InternalError{}
		}
		s.refuse(w, r, at, err)
		if res.Outcome == stream.OutcomeClientDisconnect || res.Outcome == stream.OutcomeShutdown {
			acc.SetStreamOutcome(observability.StreamOutcome(res.Outcome))
		}
		return
	}

	class := observability.ClassNone
	if res.ErrorClass != "" {
		class = observability.ErrorClass(res.ErrorClass)
	}
	acc.SetStreamOutcome(observability.StreamOutcome(res.Outcome))
	s.recordUsage(acc, res.Usage, req.InputTokensEstimate)
	acc.SetReasoningEvidence(res.ThinkingBlocks, res.SealedBlocks, 0, res.ToolCalls)
	if class != observability.ClassNone {
		// The response status stays 200 on an in-stream error, so the
		// class is recorded here rather than derived from the status.
		acc.SetError("", class)
	}
	at.setClass(class)
}

// recordUsage writes the four token counts to the request record. A count the
// upstream did not report is NotReported; input falls back to the gateway
// estimate, and `usage_source` says which counts were real.
func (s *Server) recordUsage(acc *observability.Accumulator, u stream.Usage, inputEstimate int) {
	in, out, cache, reasoning := observability.NotReported, observability.NotReported, observability.NotReported, observability.NotReported
	if u.InputReported {
		in = u.InputTokens
	}
	if u.OutputReported {
		out = u.OutputTokens
	}
	if u.CacheReadInputReported {
		cache = u.CacheReadInputTokens
	}
	if u.ReasoningTokensReported {
		reasoning = u.ReasoningTokens
	}
	source := observability.UsageUpstream
	switch {
	case !u.InputReported && !u.OutputReported:
		source = observability.UsageEstimate
		in = inputEstimate
	case !u.InputReported || !u.OutputReported:
		source = observability.UsageMixed
		if !u.InputReported {
			in = inputEstimate
		}
	}
	acc.SetUsage(in, out, cache, reasoning, source)
}

// jsonMessages serves a non-streamed request by assembling the stream (design
// 6.4). A non-streamed request has no commit deadline and no pings, and every
// failure is an HTTP status.
func (s *Server) jsonMessages(w http.ResponseWriter, r *http.Request, up upstream.Upstream, req *upstream.Request, at *attempt) {
	ctx := r.Context()
	acc := observability.AccumulatorFrom(ctx)
	src, err := at.open(ctx, up, req)
	if err != nil {
		s.refuse(w, r, at, err)
		return
	}
	defer src.Close()
	asm, err := translate.Assemble(src, translate.AssembleOptions{
		StopSequences: req.StopSequences,
		MaxTokens:     req.MaxTokens,
		Enforce:       up.Capabilities(req.Route.Model).Enforce,
	})
	if err != nil {
		s.refuse(w, r, at, err)
		return
	}
	s.recordUsage(acc, asm.Usage, req.InputTokensEstimate)
	acc.SetReasoningEvidence(asm.ThinkingBlocks, asm.SealedBlocks, 0, asm.ToolCalls)
	envelope.WriteResponse(w, asm.Response(req.RequestedModel, req.InputTokensEstimate))
}
