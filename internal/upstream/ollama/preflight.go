package ollama

import (
	"context"
	"log/slog"

	"github.com/prompted-labs/prompted-gateway/internal/observability"
	"github.com/prompted-labs/prompted-gateway/internal/stream"
	"github.com/prompted-labs/prompted-gateway/internal/upstream"
)

// The overlay preflights and the post-hoc truncation detector.

// openPlan is what the preflight decides for one Open.
type openPlan struct {
	// emitThinking: the client enabled thinking and the model can do it. When
	// false the thinking config is omitted and upstream thinking blocks are
	// hidden.
	emitThinking bool
	// onFinish, when set, is called by the decoder with the final usage of a clean
	// stream (the truncation detector). Nil when the detector cannot apply.
	onFinish func(stream.Usage)
}

// truncationMinEstimate is the detector's floor: below it a small prompt can
// legitimately report a much smaller count.
const truncationMinEstimate = 4096

// TruncationSuspected is the truncation condition on the two numbers: the gateway's
// input estimate is above 4096 and the upstream's reported total input
// (input_tokens plus cache_read_input_tokens, from the LAST message_delta) is
// under half of it. The caller checks the third leg, that the model was not
// loaded when the request began.
func TruncationSuspected(estimate, totalInput int) bool {
	return estimate > truncationMinEstimate && totalInput*2 < estimate
}

// preflight runs the overlay checks in the order a refusal is cheapest: the
// non-chat refusal, tools, images, then the overflow check against the loaded
// context. Every refusal is a closed-table error issued before any inference
// call. With an unknown overlay nothing is refused and the request passes
// through: the daemon's own answer is mapped by status as before.
func (a *Adapter) preflight(ctx context.Context, req *upstream.Request) (openPlan, error) {
	var plan openPlan
	norm := NormalizeName(req.Route.Model)
	pf := a.facts(ctx, norm)
	ov := pf.ov
	if ov.Known {
		switch {
		case !ov.Completion:
			return plan, upstream.NewError(upstream.MsgOllamaNotChat)
		case len(req.Tools) > 0 && !ov.Tools:
			return plan, upstream.NewError(upstream.MsgOllamaNoTools)
		case requestHasImage(req) && !ov.Vision:
			return plan, upstream.NewError(upstream.MsgImagesUnsupportedModel)
		}
	}
	// Thinking the model cannot do is omitted, not refused, and the blocks the
	// upstream might still send are hidden like any unsolicited thinking.
	plan.emitThinking = req.Thinking.Enabled() && !(ov.Known && !ov.Thinking)

	loaded := 0
	if !pf.tagsFailed {
		loaded = a.loadedContext(ctx, norm)
	}
	if loaded > 0 && req.InputTokensEstimate > loaded {
		return plan, upstream.NewError(upstream.MsgPromptTooLong)
	}
	if loaded == 0 && req.InputTokensEstimate > truncationMinEstimate {
		est := req.InputTokensEstimate
		plan.onFinish = func(u stream.Usage) { a.detectTruncation(ctx, norm, est, u) }
	}
	return plan, nil
}

// requestHasImage reports an image block anywhere in the request's content.
func requestHasImage(req *upstream.Request) bool {
	if blocksHaveImage(req.System.Blocks) {
		return true
	}
	for _, m := range req.Messages {
		if blocksHaveImage(m.Content) {
			return true
		}
	}
	return false
}

func blocksHaveImage(bs []upstream.Block) bool {
	for _, b := range bs {
		if b.Type == upstream.BlockImage {
			return true
		}
		if b.Type == upstream.BlockToolResult && blocksHaveImage(b.Content) {
			return true
		}
	}
	return false
}

// detectTruncation is the post-hoc detector. It runs once, at the clean
// end of a stream, for a request whose model was not loaded when it began and
// whose estimate was above 4096. It writes one warn_truncation_suspected with
// four bounded fields and marks the request record; it never fails the request
// and carries no model text.
func (a *Adapter) detectTruncation(ctx context.Context, norm string, estimate int, u stream.Usage) {
	if !u.InputReported {
		return
	}
	total := u.InputTokens
	if u.CacheReadInputReported {
		total += u.CacheReadInputTokens
	}
	if !TruncationSuspected(estimate, total) {
		return
	}
	observability.AccumulatorFrom(ctx).SetTruncationSuspected(true)
	if a.cfg.Logger == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("event", observability.EventWarnTruncation),
		slog.Int("log_schema", observability.LogSchema),
		slog.Bool("ollama_truncation_suspected", true),
		slog.Int("estimate_input_tokens", estimate),
		slog.Int("upstream_input_tokens", total),
	}
	if n, ok := a.postCallContext(ctx, norm); ok {
		attrs = append(attrs, slog.Int("ollama_context_length", n))
	}
	a.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, observability.EventWarnTruncation, attrs...)
}
