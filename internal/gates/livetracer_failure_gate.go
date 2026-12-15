package gates

import (
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"
)

// The live runner's rules for an in-stream failure event. The tracer reads and
// classifies the event (the tracer failure-event gate); these rules pin how the live
// runner acts on the result, so a failing stream can never choose a model, start the
// tracer, or be counted by a hand-rolled rule:
//
//	1. livePingNote is the one switch that accounts a ping's stream: the model
//	   refusal is recorded and neither counts nor resets, any other failure event is
//	   one counted failure, and so is a stream whose events had no object data;
//	2. livePingNote is called once, in livePingCase, only when the run did not end in
//	   an error, and the two opener methods it uses are called from nowhere else;
//	3. the opener's accounting is the pinned one: the count before an accepted open is
//	   kept in prior (written once, in observe), the model refusal puts it back, a
//	   counted failure sets prior plus one and ends the run at two in a row;
//	4. finalStop turns the tracer's rate stop reason into the rate_limited
//	   word and any other stop error into identity;
//	5. the stop words are exactly the nine of the closed list (no other stop word), and
//	   the consecutive-failure limit is two;
//	6. the live runner holds no literal of the failure-event class word, of any rate,
//	   quota or auth-denial word, and names model_not_found only in liveModelRefused: the
//	   classification is the tracer's alone, and ClassifyFailure is called once;
//	7. the two failure terminal lines are printed only under the class test, each
//	   with its words bounded by liveWord and the body by liveBody.
//
// Syntactic only. Everything unexported here is prefixed live (this gate extends
// RunLiveRunnerGate) and reuses the word lists of the tracer failure-event gate.

// liveGStopWords is the closed list of stop words that may reach the terminal.
var liveGStopWords = map[string]string{
	"stopIdentity": "identity", "stopRateLimited": "rate_limited", "stopConsecutive": "consecutive_failures",
	"stopCeiling": "ceiling", "stopStore": "store", "stopDeadline": "deadline", "stopCancelled": "cancelled",
	"stopNoModel": "no_model", "stopLiteBody": "lite_body",
}

// liveGMethod finds a method of the counting opener by name.
func (s *liveGState) liveGMethod(name string) (*ast.FuncDecl, *liveGFile) {
	for _, f := range s.files {
		for _, d := range f.f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && fd.Name.Name == name {
				return fd, f
			}
		}
	}
	return nil, nil
}

// liveGStmts renders the simple statements the rules compare.
func liveGStmts(list []ast.Stmt) []string {
	var out []string
	for _, st := range list {
		switch x := st.(type) {
		case *ast.AssignStmt:
			var l, r []string
			for _, e := range x.Lhs {
				l = append(l, types.ExprString(e))
			}
			for _, e := range x.Rhs {
				r = append(r, types.ExprString(e))
			}
			out = append(out, strings.Join(l, ", ")+" "+x.Tok.String()+" "+strings.Join(r, ", "))
		case *ast.ExprStmt:
			out = append(out, types.ExprString(x.X))
		case *ast.ReturnStmt:
			var r []string
			for _, e := range x.Results {
				r = append(r, types.ExprString(e))
			}
			out = append(out, "return "+strings.Join(r, ", "))
		default:
			out = append(out, "?")
		}
	}
	return out
}

func (s *liveGState) checkFailureRules() {
	var live *liveGFile
	for _, f := range s.files {
		if f.base == "live_test.go" {
			live = f
		}
	}
	if live == nil {
		return
	}
	// ping accounting
	if fd, f := s.funcDecl("livePingNote"); fd == nil {
		s.add(nil, nil, "ping accounting: livePingNote is missing")
	} else {
		type arm struct{ cond, call string }
		want := []arm{
			{"sr.FailureEvent && tracer.ClassifyFailure(sr.Code, sr.Type) == tracer.FailureModelRefused", "op.noteModelRefused()"},
			{"sr.FailureEvent", "op.noteCounted()"},
			{"sr.Accepted && len(sr.Events) > 0 && sr.ObjectEvents == 0", "op.noteCounted()"},
		}
		ok := f == live && fd.Body != nil && len(fd.Body.List) == 1
		if ok {
			sw, isSw := fd.Body.List[0].(*ast.SwitchStmt)
			ok = isSw && sw.Init == nil && sw.Tag == nil && len(sw.Body.List) == len(want)
			if ok {
				for i, w := range want {
					cc, isCC := sw.Body.List[i].(*ast.CaseClause)
					if !isCC || len(cc.List) != 1 || types.ExprString(cc.List[0]) != w.cond || len(cc.Body) != 1 || liveGStmts(cc.Body)[0] != w.call {
						ok = false
						break
					}
				}
			}
		}
		if !ok {
			s.add(f, fd, "ping accounting: livePingNote is not exactly the three pinned arms: the model refusal is recorded and neither counts nor resets, any other failure event and an object-less stream are one counted failure")
		}
	}
	// ping note call
	notes, direct := 0, 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch types.ExprString(c.Fun) {
			case "livePingNote":
				notes++
				enc := liveGEnclosing(f.f, c)
				okUse := f == live && enc == "livePingCase" && len(c.Args) == 2 && types.ExprString(c.Args[0]) == "op" && types.ExprString(c.Args[1]) == "sr"
				if okUse {
					// it is the sole statement of `if runErr == nil`
					okUse = false
					ast.Inspect(live.f, func(m ast.Node) bool {
						if is, isIf := m.(*ast.IfStmt); isIf && types.ExprString(is.Cond) == "runErr == nil" && len(is.Body.List) == 1 {
							if es, isES := is.Body.List[0].(*ast.ExprStmt); isES && es.X == ast.Expr(c) {
								okUse = true
							}
						}
						return true
					})
				}
				if !okUse {
					s.add(f, c, "ping note call: livePingNote is called other than as the sole statement of `if runErr == nil` in livePingCase")
				}
			case "op.noteModelRefused", "op.noteCounted", "o.noteModelRefused", "o.noteCounted":
				direct++
				if liveGEnclosing(f.f, c) != "livePingNote" {
					s.add(f, c, "ping note call: the opener's stream accounting is called outside livePingNote")
				}
			}
			return true
		})
	}
	if notes != 1 {
		s.add(live, live.f, "ping note call: livePingNote must be called exactly once")
	}
	if direct != 3 {
		s.add(live, live.f, "ping note call: livePingNote must call the opener's two accounting methods exactly three times")
	}
	// opener count
	if fd, f := s.liveGMethod("noteModelRefused"); fd == nil {
		s.add(nil, nil, "opener count: noteModelRefused is missing")
	} else if got := liveGStmts(fd.Body.List); len(got) != 3 || got[0] != "o.mu.Lock()" || got[1] != "o.failures = o.prior" || got[2] != "o.mu.Unlock()" {
		s.add(f, fd, "opener count: noteModelRefused is not exactly: lock, `o.failures = o.prior`, unlock")
	}
	if fd, f := s.liveGMethod("noteCounted"); fd == nil {
		s.add(nil, nil, "opener count: noteCounted is missing")
	} else {
		got := liveGStmts(fd.Body.List)
		ok := len(got) == 5 && got[0] == "o.mu.Lock()" && got[1] == "o.failures = o.prior + 1" && got[2] == "n := o.failures" && got[3] == "o.mu.Unlock()"
		if ok {
			is, isIf := fd.Body.List[4].(*ast.IfStmt)
			ok = isIf && is.Init == nil && is.Else == nil && types.ExprString(is.Cond) == "n >= maxConsecutiveNA" && len(is.Body.List) == 1 && liveGStmts(is.Body.List)[0] == "o.halt(stopConsecutive)"
		}
		if !ok {
			s.add(f, fd, "opener count: noteCounted is not exactly: one failure on top of the count before the open, and two in a row end the run")
		}
	}
	priors := 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, l := range as.Lhs {
				switch types.ExprString(l) {
				case "o.prior":
					priors++
					if liveGEnclosing(f.f, as) != "observe" || len(as.Rhs) != 1 || types.ExprString(as.Rhs[0]) != "o.failures" {
						s.add(f, as, "opener count: o.prior is written other than as `o.prior = o.failures` in observe")
					}
				case "o.failures":
					if enc := liveGEnclosing(f.f, as); enc != "observe" && enc != "noteModelRefused" && enc != "noteCounted" {
						s.add(f, as, "opener count: the failure count is written outside observe, noteModelRefused and noteCounted")
					}
				}
			}
			return true
		})
	}
	if priors != 1 {
		s.add(live, live.f, "opener count: o.prior must be written exactly once, in observe")
	}
	// final stop
	if fd, f := s.funcDecl("finalStop"); fd == nil {
		s.add(nil, nil, "final stop: finalStop is missing")
	} else {
		ok := false
		ast.Inspect(fd, func(n ast.Node) bool {
			cc, isCC := n.(*ast.CaseClause)
			if !isCC || len(cc.List) != 1 || types.ExprString(cc.List[0]) != "errors.As(runErr, &stop)" || len(cc.Body) != 2 {
				return true
			}
			is, isIf := cc.Body[0].(*ast.IfStmt)
			r, isRet := cc.Body[1].(*ast.ReturnStmt)
			if isIf && isRet && is.Init == nil && is.Else == nil && types.ExprString(is.Cond) == "stop.Reason == tracer.StopRateLimited" && len(is.Body.List) == 1 &&
				liveGStmts(is.Body.List)[0] == "return stopRateLimited" && len(r.Results) == 1 && types.ExprString(r.Results[0]) == "stopIdentity" {
				ok = true
			}
			return true
		})
		if !ok {
			s.add(f, fd, "final stop: finalStop does not map the tracer's rate stop reason to stopRateLimited and any other stop error to stopIdentity")
		}
	}
	// stop words
	for name, want := range liveGStopWords {
		e, f := s.constExpr(name)
		if e == nil {
			s.add(nil, nil, "stop words: the stop constant "+name+" is missing")
			continue
		}
		if v, ok := s.str(e, 0); !ok || v != want {
			s.add(f, e, "stop words: the stop constant "+name+" does not hold "+want)
		}
	}
	for _, f := range s.files {
		if f.proof {
			continue
		}
		for _, d := range f.f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for _, n := range vs.Names {
					if strings.HasPrefix(n.Name, "stop") {
						if _, pinned := liveGStopWords[n.Name]; !pinned {
							s.add(f, n, "stop words: a stop word that is not on the closed list: "+n.Name)
						}
					}
				}
			}
		}
	}
	if e, f := s.constExpr("maxConsecutiveNA"); e == nil {
		s.add(nil, nil, "stop words: maxConsecutiveNA is missing")
	} else if n, ok := s.num(e, 0); !ok || n != 2 {
		s.add(f, e, "stop words: the consecutive-failure limit is not two")
	}
	// failure words
	words := map[string]bool{"stream_error_event": true}
	for _, l := range [][]string{tracerFailRateCode, tracerFailRateEither, tracerFailAuthCode} {
		for _, w := range l {
			words[w] = true
		}
	}
	classifyCalls, mnf := 0, 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if v, ok := stringLit(x); ok {
					if words[v] {
						s.add(f, x, "failure words: the live runner holds the literal "+strconv.Quote(v)+": the failure words and the class word are the tracer's alone")
					}
					if v == "model_not_found" {
						mnf++
						if liveGEnclosing(f.f, x) != "liveModelRefused" {
							s.add(f, x, "failure words: model_not_found is named outside liveModelRefused")
						}
					}
				}
			case *ast.CallExpr:
				if types.ExprString(x.Fun) == "tracer.ClassifyFailure" {
					classifyCalls++
					if liveGEnclosing(f.f, x) != "livePingNote" {
						s.add(f, x, "failure words: tracer.ClassifyFailure is called outside livePingNote")
					}
				}
			}
			return true
		})
	}
	if classifyCalls != 1 {
		s.add(live, live.f, "failure words: tracer.ClassifyFailure must be called exactly once, in livePingNote")
	}
	if mnf != 1 {
		s.add(live, live.f, "failure words: model_not_found must be named exactly once, in liveModelRefused")
	}
	// failure lines
	under := map[*ast.CallExpr]string{}
	ast.Inspect(live.f, func(n ast.Node) bool {
		is, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		cond := types.ExprString(is.Cond)
		if cond != "p.Class == tracer.ClassFailureEvent" && cond != "sr.Class == tracer.ClassFailureEvent" {
			return true
		}
		ast.Inspect(is.Body, func(m ast.Node) bool {
			if c, ok := m.(*ast.CallExpr); ok && types.ExprString(c.Fun) == "liveEmit" {
				under[c] = cond
			}
			return true
		})
		return true
	})
	emits := 0
	for _, f := range s.files {
		if f.proof {
			continue
		}
		ast.Inspect(f.f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || types.ExprString(c.Fun) != "liveEmit" || len(c.Args) == 0 {
				return true
			}
			lit, ok := c.Args[0].(*ast.BasicLit)
			if !ok {
				return true
			}
			format, _ := strconv.Unquote(lit.Value)
			if !strings.HasPrefix(format, "live: failure ") {
				return true
			}
			emits++
			cond := under[c]
			wantCond, wantNames := "p.Class == tracer.ClassFailureEvent", []string{"liveWord", "liveWord", "liveBody"}
			if strings.HasPrefix(format, "live: failure step ") {
				wantCond, wantNames = "sr.Class == tracer.ClassFailureEvent", []string{"liveWord", "liveWord"}
			}
			if cond != wantCond {
				s.add(f, c, "failure lines: a failure line is printed outside the class test `"+wantCond+"`")
			}
			args := c.Args[1:]
			if len(args) != len(wantNames) {
				s.add(f, c, "failure lines: a failure line has the wrong number of arguments")
				return true
			}
			for i, a := range args {
				call, isCall := a.(*ast.CallExpr)
				if !isCall || types.ExprString(call.Fun) != wantNames[i] {
					s.add(f, a, "failure lines: a failure line argument is not bounded by "+wantNames[i])
				}
			}
			return true
		})
	}
	if emits != 2 {
		s.add(live, live.f, "failure lines: the live runner must print exactly the two failure lines (ping and step)")
	}
}
