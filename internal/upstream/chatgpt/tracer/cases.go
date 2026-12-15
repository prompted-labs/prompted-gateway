package tracer

import "encoding/json"

// ID names a tracer case. A T-n id is the number of one tracer case: T-1 to T-10
// are the ten cases in run order, T-11a and T-11b are the two orphan variants,
// and T-1b is the alternative hello of the ping phase.
type ID string

// The cases.
const (
	T1   ID = "T-1"   // hello
	T2   ID = "T-2"   // a forced tool call and its function_call_output round trip
	T3   ID = "T-3"   // reasoning with include
	T4   ID = "T-4"   // replay: reasoning id kept, function_call item id kept
	T5   ID = "T-5"   // replay: reasoning id removed, function_call item id kept
	T6   ID = "T-6"   // replay: reasoning id kept, function_call item id removed
	T7   ID = "T-7"   // replay: both ids removed
	T8   ID = "T-8"   // one inline developer message
	T9   ID = "T-9"   // a loose tool schema with strict false
	T10  ID = "T-10"  // does the service read a replayed reasoning item: the same turn with and without it
	T11a ID = "T-11a" // orphan variant: the reasoning item followed by an output item
	T11b ID = "T-11b" // orphan variant: the reasoning item alone, then the next user message

	// T1B is ping body B: the T-1 hello in another arrangement. It is not in
	// IDs(): RunAll never runs it, only the live runner's ping phase names it.
	T1B ID = "T-1b"
)

// IDs lists every case in run order.
func IDs() []ID { return []ID{T1, T2, T3, T4, T5, T6, T7, T8, T9, T10, T11a, T11b} }

var titles = map[ID]string{
	T1:   "hello",
	T2:   "forced tool call and function_call_output round trip",
	T3:   "reasoning with include (a tool call follows, so later cases can replay the turn)",
	T4:   "replay, reasoning id kept, function_call item id kept",
	T5:   "replay, reasoning id removed, function_call item id kept",
	T6:   "replay, reasoning id kept, function_call item id removed",
	T7:   "replay, both ids removed",
	T8:   "one inline developer message",
	T9:   "loose tool schema, strict false: are optional parameters absent or null",
	T10:  "is the reasoning item read: the same replay turn with and without it",
	T11a: "orphan variant (a): reasoning item followed by an output item",
	T11b: "orphan variant (b): reasoning item alone, then the next user message",
	T1B:  "hello, second arrangement (ping B; not part of the run order)",
}

// Title returns a case's one-line title.
func Title(id ID) string { return titles[id] }

// The prompts are short neutral sentences written for this tracer.
const (
	promptHello  = "hello"
	promptCall   = "Use the lookup_unit tool once for the unit meter."
	promptReason = "Think it over, then use the lookup_unit tool once for the unit kilogram."
	promptNote   = "Use the read_note tool once for the note named todo."
	promptDev    = "Reply with one short lowercase word."
	promptNext   = "Thanks. Say done."
	toolResult   = "1.0"
	asstText     = "ok."
	devText      = "Keep answers lowercase."
)

// why words for a skipped step.
const (
	whyNoCapture = "earlier capture missing"
	whyNoCall    = "no function_call item in the earlier capture"
	whyNoReason  = "no reasoning item in the earlier capture"
)

// step is one request of a case. build returns the body, or a skip word.
type step struct {
	label string
	build func(r *Runner) (body []byte, skip string, err error)
}

type caseDef struct {
	id    ID
	steps []step
}

func (r *Runner) req(input []any) request {
	return request{input: input, instruction: r.cfg.Instructions, model: r.cfg.Model, effort: r.cfg.Effort}
}

func (r *Runner) plain(input []any) ([]byte, string, error) {
	b, err := r.req(input).marshal()
	return b, "", err
}

// replayParts are the pieces of the T-3 turn the replay cases reuse.
type replayParts struct {
	reasoning json.RawMessage
	call      callRef
}

func (r *Runner) parts() (replayParts, string) {
	prev := r.session[T3]
	if len(prev) == 0 || !prev[0].Accepted {
		return replayParts{}, whyNoCapture
	}
	rs, ok := prev[0].firstOfType("reasoning")
	if !ok {
		return replayParts{}, whyNoReason
	}
	call, ok := prev[0].call()
	if !ok {
		return replayParts{}, whyNoCall
	}
	return replayParts{reasoning: rs, call: call}, ""
}

// replay builds the replay body of T-4 to T-7 and the "with" half of T-10.
func (r *Runner) replay(reasonID, callID bool) ([]byte, string, error) {
	p, why := r.parts()
	if why != "" {
		return nil, why, nil
	}
	rs, err := reasoningItem(p.reasoning, reasonID)
	if err != nil {
		return nil, "", err
	}
	q := r.req([]any{userMsg(promptReason), rs, functionCallItem(p.call, callID), functionOutputItem(p.call, toolResult)})
	q.tools, q.toolChoice, q.reasoning = []any{lookupTool()}, "auto", true
	b, err := q.marshal()
	return b, "", err
}

// withoutReasoning is the same turn with the reasoning item left out (T-10).
func (r *Runner) withoutReasoning() ([]byte, string, error) {
	p, why := r.parts()
	if why != "" {
		return nil, why, nil
	}
	q := r.req([]any{userMsg(promptReason), functionCallItem(p.call, true), functionOutputItem(p.call, toolResult)})
	q.tools, q.toolChoice, q.reasoning = []any{lookupTool()}, "auto", true
	b, err := q.marshal()
	return b, "", err
}

// orphan builds T-11a (followed) and T-11b (alone).
func (r *Runner) orphan(followed bool) ([]byte, string, error) {
	p, why := r.parts()
	if why != "" {
		return nil, why, nil
	}
	rs, err := reasoningItem(p.reasoning, true)
	if err != nil {
		return nil, "", err
	}
	input := []any{userMsg(promptReason), rs}
	if followed {
		input = append(input, asstMsg(asstText))
	}
	input = append(input, userMsg(promptNext))
	q := r.req(input)
	q.reasoning = true
	b, err := q.marshal()
	return b, "", err
}

func (r *Runner) caseDefs() []caseDef {
	return []caseDef{
		{T1, []step{{"hello", func(r *Runner) ([]byte, string, error) { return r.plain([]any{userMsg(promptHello)}) }}}},
		{T2, []step{
			{"call", func(r *Runner) ([]byte, string, error) {
				q := r.req([]any{userMsg(promptCall)})
				q.tools, q.toolChoice = []any{lookupTool()}, forced(toolLookup)
				b, err := q.marshal()
				return b, "", err
			}},
			{"round trip", func(r *Runner) ([]byte, string, error) {
				prev := r.session[T2]
				if len(prev) == 0 || !prev[0].Accepted {
					return nil, whyNoCapture, nil
				}
				call, ok := prev[0].call()
				if !ok {
					return nil, whyNoCall, nil
				}
				q := r.req([]any{userMsg(promptCall), functionCallItem(call, true), functionOutputItem(call, toolResult)})
				q.tools, q.toolChoice = []any{lookupTool()}, "auto"
				b, err := q.marshal()
				return b, "", err
			}},
		}},
		{T3, []step{{"reasoning", func(r *Runner) ([]byte, string, error) {
			q := r.req([]any{userMsg(promptReason)})
			q.tools, q.toolChoice, q.reasoning = []any{lookupTool()}, "required", true
			b, err := q.marshal()
			return b, "", err
		}}}},
		{T4, []step{{"replay", func(r *Runner) ([]byte, string, error) { return r.replay(true, true) }}}},
		{T5, []step{{"replay", func(r *Runner) ([]byte, string, error) { return r.replay(false, true) }}}},
		{T6, []step{{"replay", func(r *Runner) ([]byte, string, error) { return r.replay(true, false) }}}},
		{T7, []step{{"replay", func(r *Runner) ([]byte, string, error) { return r.replay(false, false) }}}},
		{T8, []step{{"developer", func(r *Runner) ([]byte, string, error) {
			return r.plain([]any{devMsg(devText), userMsg(promptDev)})
		}}}},
		{T9, []step{{"loose schema", func(r *Runner) ([]byte, string, error) {
			q := r.req([]any{userMsg(promptNote)})
			q.tools, q.toolChoice = []any{looseTool()}, forced(toolLoose)
			b, err := q.marshal()
			return b, "", err
		}}}},
		{T10, []step{
			{"with reasoning item", func(r *Runner) ([]byte, string, error) { return r.replay(true, true) }},
			{"without reasoning item", func(r *Runner) ([]byte, string, error) { return r.withoutReasoning() }},
		}},
		{T11a, []step{{"pair", func(r *Runner) ([]byte, string, error) { return r.orphan(true) }}}},
		{T11b, []step{{"orphan", func(r *Runner) ([]byte, string, error) { return r.orphan(false) }}}},
		{T1B, []step{{"hello B", func(r *Runner) ([]byte, string, error) {
			b, err := PingBodyLite(r.cfg.Model)
			return b, "", err
		}}}},
	}
}

// Verdict words of T-10, which asks whether a replayed reasoning item is actually
// read by the service. Acceptance alone is never reported as carried.
const (
	VerdictCarried            = "carried"
	VerdictAcceptedNotCarried = "accepted-not-carried"
	VerdictRejected           = "rejected"
	VerdictIncomplete         = "incomplete"
)

// Carried decides the T-10 verdict from its two steps: the item is carried iff the
// response with the reasoning item reports more input tokens than the one without
// it.
func Carried(with, without *StepResult) string {
	switch {
	case with == nil || without == nil || with.Skipped || without.Skipped:
		return VerdictIncomplete
	case !with.Accepted || !without.Accepted:
		return VerdictRejected
	case with.Usage == nil || without.Usage == nil || with.Usage.Input < 0 || without.Usage.Input < 0:
		return VerdictIncomplete
	case with.Usage.Input > without.Usage.Input:
		return VerdictCarried
	}
	return VerdictAcceptedNotCarried
}
