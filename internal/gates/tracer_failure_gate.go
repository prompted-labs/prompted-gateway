package gates

import (
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"reflect"
	"strconv"
	"strings"
)

// The tracer failure gate: an in-stream failure event. A 200 reply can carry the
// refusal inside its stream; the tracer reads exactly two bounded words from such an
// event and classifies it. This gate pins that shape in the tracer's source, where it
// lives, so the set of names, the paths read, the bounds, the word lists, the order of
// the stops and the closed class list cannot drift without a gate going red. Each rule
// below is the label its hits carry:
//
//	name set      the failure set is exactly the two literals error and response.failed,
//	              tested by one membership function;
//	name sources  both name sources count: the event-line name and the data JSON type
//	              are each tested by that function in the one decision of inspectEvent;
//	decoders      the decoders name only the allowed fields (type, code, error, response;
//	              code and type; error), each as raw JSON; no map, no interface decode, no
//	              message, param or text field; the decode targets are the three decoders
//	              only;
//	bounds        the word charset is exactly ^[a-z0-9_.-]{1,64}$, data above 64 KiB is
//	              not parsed, and the two kept words come only through the bound;
//	word lists    the three literal lists (rate and quota stop words, the two words
//	              matched on code or type, the four auth-denial words) and the model
//	              refusal word are the pinned ones, in order, with none added and none
//	              removed;
//	precedence and stops
//	              ClassifyFailure holds the required precedence (identity, rate and quota,
//	              model refusal, other) with each list leading to its own kind, and
//	              failureStop maps identity and rate to the two stop reasons and nothing
//	              else; the stop reasons are exactly identity and rate_limited (no
//	              other stop word);
//	identity function
//	              identityPoint is the one identity function and the failure path calls it;
//	class list    the class list is closed: every class assignment in the tracer is
//	              one of the pinned words, and the constants ClassFailureEvent
//	              (stream_error_event) and ClassNoObject (upstream_protocol) hold
//	              their pinned values;
//	branch contents
//	              the failure branch of send assigns only the flag, the class and the two
//	              bounded words and ends the read; no other assignment writes a code or a
//	              type from anything but a status error or that branch;
//	nothing kept  nothing of a failure event, and nothing after it, is kept: the
//	              collector and the capture buffer are fed only after the failure branch;
//	send return   send ends by returning the stop error the failure branch set.
//
// Syntactic only: it reads the tracer's source, not what the backend answers.
// Everything unexported here is prefixed tracerFail so it cannot collide with
// another gate file's helpers.
const (
	tracerFailDir  = "internal/upstream/chatgpt/tracer/"
	tracerFailFile = tracerFailDir + "failure.go"
	tracerFailRun  = tracerFailDir + "run.go"
)

var (
	tracerFailNames      = []string{"error", "response.failed"}
	tracerFailRateCode   = []string{"rate_limit_exceeded", "slow_down", "insufficient_quota", "credit_balance_exhausted", "usage_not_included", "budget_reached", "api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded"}
	tracerFailRateEither = []string{"usage_limit_reached", "route_rate_limit_exceeded"}
	tracerFailAuthCode   = []string{"runtime_assertion_invalid", "runtime_instance_paused", "runtime_instance_revoked", "invalid_agent_instance_assertion"}
	tracerFailJSONTags   = map[string]bool{"type": true, "code": true, "error": true, "response": true}
	tracerFailStructs    = map[string][][3]string{
		"failEnv":  {{"Type", "json.RawMessage", "type"}, {"Code", "json.RawMessage", "code"}, {"Error", "json.RawMessage", "error"}, {"Response", "json.RawMessage", "response"}},
		"failErr":  {{"Code", "json.RawMessage", "code"}, {"Type", "json.RawMessage", "type"}},
		"failResp": {{"Error", "json.RawMessage", "error"}},
	}
	// the class words the tracer may assign, and the values of the two class constants
	tracerFailClassLits   = map[string]bool{"store": true, "request_error": true, "stream_error": true, "capture_too_large": true, "capture_malformed": true}
	tracerFailClassConsts = map[string]string{"ClassFailureEvent": "stream_error_event", "ClassNoObject": "upstream_protocol"}
	tracerFailStopConsts  = map[string]string{"StopIdentity": "identity", "StopRateLimited": "rate_limited"}
)

// RunTracerFailureGate checks the tracer's in-stream failure event handling. It is
// fail-closed: a missing function, variable or constant is a hit.
func RunTracerFailureGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(rel string) bool { return strings.HasPrefix(rel, tracerFailDir) && strings.HasSuffix(rel, ".go") })
	if err != nil {
		return nil, err
	}
	var hits []Hit
	add := func(rel string, n ast.Node, what string) {
		line := 0
		if n != nil && n.Pos().IsValid() {
			line = fset.Position(n.Pos()).Line
		}
		hits = append(hits, Hit{File: rel, N: line, Text: "tracer failure event: " + what})
	}
	if len(parsed) == 0 {
		add(tracerFailDir, nil, "the tracer source was not found: the gate scanned nothing")
		return hits, nil
	}
	funcs := map[string]*ast.FuncDecl{}
	methods := map[string]*ast.FuncDecl{}
	funcFile := map[string]string{}
	vars := map[string]ast.Expr{} // package-level var and const values
	consts := map[string]ast.Expr{}
	structs := map[string]*ast.StructType{}
	var failFile, runFile *ast.File
	for _, pf := range parsed {
		if pf.rel == tracerFailFile {
			failFile = pf.f
		}
		if pf.rel == tracerFailRun {
			runFile = pf.f
		}
		for _, d := range pf.f.Decls {
			switch x := d.(type) {
			case *ast.FuncDecl:
				if x.Recv != nil {
					if methods[x.Name.Name] == nil {
						methods[x.Name.Name] = x
					}
				} else {
					if _, dup := funcs[x.Name.Name]; dup {
						add(pf.rel, x, "a function is declared twice: "+x.Name.Name)
					}
					funcs[x.Name.Name], funcFile[x.Name.Name] = x, pf.rel
				}
			case *ast.GenDecl:
				for _, sp := range x.Specs {
					switch v := sp.(type) {
					case *ast.ValueSpec:
						for i, nm := range v.Names {
							if i < len(v.Values) {
								if x.Tok == token.CONST {
									consts[nm.Name] = v.Values[i]
								} else {
									vars[nm.Name] = v.Values[i]
								}
							}
						}
					case *ast.TypeSpec:
						if st, ok := v.Type.(*ast.StructType); ok {
							structs[v.Name.Name] = st
						}
					}
				}
			}
		}
	}
	if failFile == nil || runFile == nil {
		add(tracerFailFile, nil, "tracer/failure.go or tracer/run.go is missing")
		return hits, nil
	}
	need := func(name string) *ast.FuncDecl {
		fd := funcs[name]
		if fd == nil {
			add(tracerFailFile, nil, "the function "+name+" is missing")
			return nil
		}
		return fd
	}
	// str renders an expression in full (go/printer, raw), so a composite literal's
	// elements are part of what is compared; types.ExprString would elide them.
	str := func(e ast.Expr) string {
		if e == nil {
			return ""
		}
		var b strings.Builder
		if err := (&printer.Config{Mode: printer.RawFormat}).Fprint(&b, token.NewFileSet(), e); err != nil {
			return "?"
		}
		return strings.Join(strings.Fields(b.String()), " ")
	}
	lit := func(e ast.Expr) (string, bool) {
		if e == nil {
			return "", false
		}
		return stringLit(e)
	}

	// the pinned word lists
	listOf := func(name string, want []string, rule string) {
		e := vars[name]
		cl, ok := e.(*ast.CompositeLit)
		if !ok {
			add(tracerFailFile, nil, rule+" the list "+name+" is missing or is not a literal")
			return
		}
		var got []string
		for _, el := range cl.Elts {
			s, ok := lit(el)
			if !ok {
				add(tracerFailFile, el, rule+" the list "+name+" holds an element that is not a string literal")
				return
			}
			got = append(got, s)
		}
		if !reflect.DeepEqual(got, want) {
			add(tracerFailFile, cl, rule+" the list "+name+" is not exactly the pinned words in order")
		}
	}
	listOf("failureNames", tracerFailNames, "name set:")
	listOf("failureRateCode", tracerFailRateCode, "word lists:")
	listOf("failureRateEither", tracerFailRateEither, "word lists:")
	listOf("failureAuthCode", tracerFailAuthCode, "word lists:")
	if s, ok := lit(consts["failureModelRefused"]); !ok || s != "model_not_found" {
		add(tracerFailFile, nil, "word lists: failureModelRefused is not the literal model_not_found")
	}
	if s := str(consts["failureDataMax"]); s != "64 << 10" {
		add(tracerFailFile, nil, "bounds: failureDataMax is not 64 << 10")
	}
	if c, ok := vars["failureWordRE"].(*ast.CallExpr); !ok || len(c.Args) != 1 || str(c.Fun) != "regexp.MustCompile" {
		add(tracerFailFile, nil, "bounds: failureWordRE is not one regexp.MustCompile literal")
	} else if s, ok := lit(c.Args[0]); !ok || s != "^[a-z0-9_.-]{1,64}$" {
		add(tracerFailFile, c, "bounds: the word charset is not exactly ^[a-z0-9_.-]{1,64}$")
	}
	for name, want := range tracerFailClassConsts {
		if s, ok := lit(consts[name]); !ok || s != want {
			add(tracerFailFile, nil, "class list: the constant "+name+" does not hold "+want)
		}
	}
	// the Stop constants: exactly the two reasons and no others
	stopSeen := map[string]string{}
	for name, e := range consts {
		if strings.HasPrefix(name, "Stop") {
			s, _ := lit(e)
			stopSeen[name] = s
		}
	}
	if !reflect.DeepEqual(stopSeen, tracerFailStopConsts) {
		add(tracerFailRun, nil, "precedence and stops: the Stop constants are not exactly StopIdentity=identity and StopRateLimited=rate_limited: a new stop word is not allowed")
	}

	// the decoder structs
	for name, want := range tracerFailStructs {
		st := structs[name]
		if st == nil {
			add(tracerFailFile, nil, "decoders: the decoder struct "+name+" is missing")
			continue
		}
		var got [][3]string
		for _, f := range st.Fields.List {
			tag := ""
			if f.Tag != nil {
				if raw, err := strconv.Unquote(f.Tag.Value); err == nil {
					tag = reflect.StructTag(raw).Get("json")
				}
			}
			if len(f.Names) != 1 {
				add(tracerFailFile, f, "decoders: "+name+" has an embedded or grouped field")
				continue
			}
			got = append(got, [3]string{f.Names[0].Name, str(f.Type), tag})
		}
		if !reflect.DeepEqual(got, want) {
			add(tracerFailFile, st, "decoders: "+name+" does not have exactly the pinned fields, types and json tags: only type, code, error and response are named, each as raw JSON")
		}
	}
	for name, st := range structs {
		if _, pinned := tracerFailStructs[name]; pinned || st == nil {
			continue
		}
		// a struct in failure.go other than the pinned decoders and the view
		for _, pf := range parsed {
			if pf.rel != tracerFailFile {
				continue
			}
			for _, d := range pf.f.Decls {
				if g, ok := d.(*ast.GenDecl); ok {
					for _, sp := range g.Specs {
						if ts, ok := sp.(*ast.TypeSpec); ok && ts.Name.Name == name && name != "failView" {
							add(tracerFailFile, ts, "decoders: an unpinned struct "+name+" in failure.go")
						}
					}
				}
			}
		}
	}
	ast.Inspect(failFile, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Field:
			if x.Tag != nil {
				raw, _ := strconv.Unquote(x.Tag.Value)
				if tag := reflect.StructTag(raw).Get("json"); tag != "" && !tracerFailJSONTags[tag] {
					add(tracerFailFile, x, "decoders: a json tag that is not type, code, error or response: "+tag)
				}
			}
		case *ast.MapType:
			add(tracerFailFile, x, "decoders: a map type in failure.go: a generic decode would hold the message")
		case *ast.InterfaceType:
			add(tracerFailFile, x, "decoders: an interface type in failure.go: a generic decode would hold the message")
		case *ast.BasicLit:
			if s, ok := stringLit(x); ok {
				switch strings.ToLower(s) {
				case "message", "param", "msg", "text", "output", "detail", "reason", "retry_after":
					add(tracerFailFile, x, "decoders: a string literal naming a free-text field: "+s)
				}
			}
		}
		return true
	})
	// failureObj is the only decode entry: its callers name the three decoders
	targets := 0
	ast.Inspect(failFile, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "failureObj" && len(c.Args) == 2 {
			targets++
			switch str(c.Args[1]) {
			case "&env", "&er", "&resp":
			default:
				add(tracerFailFile, c, "decoders: failureObj decodes into something other than the three decoders")
			}
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && str(sel) == "json.Unmarshal" {
			enc := tracerFailFuncOf(failFile, c)
			if enc != "rawString" && enc != "failureObj" {
				add(tracerFailFile, c, "decoders: json.Unmarshal outside rawString and failureObj")
			}
		}
		return true
	})
	if targets != 5 {
		add(tracerFailFile, nil, "decoders: failureObj must be called five times (the envelope, the error object twice, the response object and its error), got "+strconv.Itoa(targets))
	}

	// isFailureName: the one membership test
	if fd := need("isFailureName"); fd != nil {
		ok := false
		if fd.Body != nil && len(fd.Body.List) == 2 {
			rg, isRange := fd.Body.List[0].(*ast.RangeStmt)
			ret, isRet := fd.Body.List[1].(*ast.ReturnStmt)
			if isRange && isRet && str(rg.X) == "failureNames" && len(rg.Body.List) == 1 && len(ret.Results) == 1 && str(ret.Results[0]) == "false" {
				if ifs, isIf := rg.Body.List[0].(*ast.IfStmt); isIf && str(ifs.Cond) == "s == n" && ifs.Init == nil && ifs.Else == nil && len(ifs.Body.List) == 1 {
					if r2, isR := ifs.Body.List[0].(*ast.ReturnStmt); isR && len(r2.Results) == 1 && str(r2.Results[0]) == "true" {
						ok = true
					}
				}
			}
		}
		if !ok {
			add(tracerFailFile, fd, "name set: isFailureName is not the one membership test over failureNames")
		}
	}

	// inspectEvent: both name sources count, and the data bound
	if fd := need("inspectEvent"); fd != nil {
		decision, bound, typeSrc := 0, 0, 0
		ast.Inspect(fd, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt:
				switch str(x.Cond) {
				case "!(isFailureName(name) || isFailureName(dataType))":
					decision++
				case "len(data) <= failureDataMax":
					bound++
				}
			case *ast.AssignStmt:
				if len(x.Lhs) == 2 && str(x.Lhs[0]) == "dataType" && len(x.Rhs) == 1 && str(x.Rhs[0]) == "rawString(env.Type)" {
					typeSrc++
				}
				for i, l := range x.Lhs {
					switch str(l) {
					case "v.code":
						if i >= len(x.Rhs) || str(x.Rhs[i]) != "failureWord(s)" {
							add(tracerFailFile, x, "bounds: v.code is assigned other than through failureWord(s)")
						}
					case "v.typ":
						if i >= len(x.Rhs) || str(x.Rhs[i]) != "failureTypeOf(er)" {
							add(tracerFailFile, x, "bounds: v.typ is assigned other than through failureTypeOf(er)")
						}
					}
				}
			}
			return true
		})
		if decision != 1 {
			add(tracerFailFile, fd, "name sources: the failure decision is not exactly `!(isFailureName(name) || isFailureName(dataType))`: both the event-line name and the data type must count")
		}
		if typeSrc != 1 {
			add(tracerFailFile, fd, "name sources: dataType is not read from the data envelope's type through rawString(env.Type)")
		}
		if bound != 1 {
			add(tracerFailFile, fd, "bounds: the parse is not guarded by `len(data) <= failureDataMax`: data above 64 KiB must not be parsed")
		}
	}
	if fd := need("failureWord"); fd != nil {
		ok := false
		if fd.Body != nil && len(fd.Body.List) == 2 {
			ifs, isIf := fd.Body.List[0].(*ast.IfStmt)
			r2, isRet := fd.Body.List[1].(*ast.ReturnStmt)
			if isIf && isRet && ifs.Init == nil && ifs.Else == nil && str(ifs.Cond) == "failureWordRE.MatchString(s)" && len(ifs.Body.List) == 1 && len(r2.Results) == 1 && str(r2.Results[0]) == `""` {
				if r1, ok1 := ifs.Body.List[0].(*ast.ReturnStmt); ok1 && len(r1.Results) == 1 && str(r1.Results[0]) == "s" {
					ok = true
				}
			}
		}
		if !ok {
			add(tracerFailFile, fd, "bounds: failureWord is not the one charset test that keeps a word or gives empty")
		}
	}
	if fd := need("failureTypeOf"); fd != nil {
		ok := false
		if fd.Body != nil && len(fd.Body.List) == 2 {
			ifs, isIf := fd.Body.List[0].(*ast.IfStmt)
			r2, isRet := fd.Body.List[1].(*ast.ReturnStmt)
			if isIf && isRet && len(ifs.Body.List) == 1 && len(r2.Results) == 1 && str(r2.Results[0]) == `""` {
				if r1, ok1 := ifs.Body.List[0].(*ast.ReturnStmt); ok1 && len(r1.Results) == 1 && str(r1.Results[0]) == "failureWord(s)" {
					ok = true
				}
			}
		}
		if !ok {
			add(tracerFailFile, fd, "bounds: failureTypeOf does not return only failureWord(s) or empty")
		}
	}

	// ClassifyFailure and failureStop
	if fd := need("ClassifyFailure"); fd != nil {
		type precedenceRule struct{ cond, ret string }
		want := []precedenceRule{
			{"identityPoint(&transport.StatusError{Code: code, Type: typ}) || failureIn(failureAuthCode[:], code)", "FailureIdentity"},
			{"failureIn(failureRateCode[:], code) || failureIn(failureRateEither[:], code) || failureIn(failureRateEither[:], typ)", "FailureRate"},
			{"code == failureModelRefused", "FailureModelRefused"},
		}
		ok := fd.Body != nil && len(fd.Body.List) == len(want)+1
		if ok {
			for i, w := range want {
				ifs, isIf := fd.Body.List[i].(*ast.IfStmt)
				if !isIf || ifs.Init != nil || ifs.Else != nil || str(ifs.Cond) != w.cond || len(ifs.Body.List) != 1 {
					ok = false
					break
				}
				r, isRet := ifs.Body.List[0].(*ast.ReturnStmt)
				if !isRet || len(r.Results) != 1 || str(r.Results[0]) != w.ret {
					ok = false
					break
				}
			}
			if r, isRet := fd.Body.List[len(want)].(*ast.ReturnStmt); !isRet || len(r.Results) != 1 || str(r.Results[0]) != "FailureOther" {
				ok = false
			}
		}
		if !ok {
			add(tracerFailFile, fd, "precedence and stops: ClassifyFailure is not the required precedence: identity (identityPoint, then the auth-denial words), rate and quota, model_not_found, other; each list leads to its own kind")
		}
	}
	if fd := need("failureStop"); fd != nil {
		ok := false
		if fd.Body != nil && len(fd.Body.List) == 2 {
			sw, isSw := fd.Body.List[0].(*ast.SwitchStmt)
			r, isRet := fd.Body.List[1].(*ast.ReturnStmt)
			if isSw && isRet && str(sw.Tag) == "ClassifyFailure(code, typ)" && len(r.Results) == 1 && str(r.Results[0]) == "nil" && len(sw.Body.List) == 2 {
				wants := [][2]string{{"FailureIdentity", "StopIdentity"}, {"FailureRate", "StopRateLimited"}}
				ok = true
				for i, w := range wants {
					cc, isCC := sw.Body.List[i].(*ast.CaseClause)
					if !isCC || len(cc.List) != 1 || str(cc.List[0]) != w[0] || len(cc.Body) != 1 {
						ok = false
						break
					}
					rr, isR := cc.Body[0].(*ast.ReturnStmt)
					if !isR || len(rr.Results) != 1 || str(rr.Results[0]) != "&StopError{Case: sr.Case, Step: sr.Label, Reason: "+w[1]+"}" {
						ok = false
						break
					}
				}
			}
		}
		if !ok {
			add(tracerFailFile, fd, "precedence and stops: failureStop is not exactly: identity gives a StopError with StopIdentity, rate gives one with StopRateLimited, anything else gives nil")
		}
	}
	// every StopError literal in the tracer names one of the two reasons
	for _, pf := range parsed {
		ast.Inspect(pf.f, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok || str(cl.Type) != "StopError" {
				return true
			}
			for _, el := range cl.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok && str(kv.Key) == "Reason" {
					if v := str(kv.Value); v != "StopIdentity" && v != "StopRateLimited" {
						add(pf.rel, cl, "precedence and stops: a StopError with a reason other than StopIdentity or StopRateLimited: "+v)
					}
				}
			}
			return true
		})
	}

	// the identity function
	if fd := need("identityPoint"); fd != nil {
		for _, pf := range parsed {
			ast.Inspect(pf.f, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "identityWords" {
					if enc := tracerFailFuncOf(pf.f, id); enc != "identityPoint" && !(enc == "" && pf.rel == tracerFailRun) {
						add(pf.rel, id, "identity function: identityWords is read outside identityPoint: it is the one identity function")
					}
				}
				return true
			})
		}
		calls := 0
		if cf := funcs["ClassifyFailure"]; cf != nil {
			ast.Inspect(cf, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok && str(c.Fun) == "identityPoint" {
					calls++
				}
				return true
			})
		}
		if calls != 1 {
			add(tracerFailFile, nil, "identity function: the failure path does not call identityPoint exactly once")
		}
	}

	// class assignments
	for _, pf := range parsed {
		ast.Inspect(pf.f, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, l := range as.Lhs {
				sel, ok := l.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Class" {
					continue
				}
				if len(as.Lhs) != len(as.Rhs) {
					add(pf.rel, as, "class list: a class is assigned from a multi-value expression the gate cannot read")
					continue
				}
				r := as.Rhs[i]
				if s, isLit := lit(r); isLit {
					if !tracerFailClassLits[s] {
						add(pf.rel, as, "class list: a class word outside the closed list: "+s)
					}
					continue
				}
				switch str(r) {
				case "ClassFailureEvent", "c.ErrorClass()":
				default:
					add(pf.rel, as, "class list: a class assigned from "+str(r)+": only a pinned word, ClassFailureEvent or the transport's own class")
				}
			}
			return true
		})
	}

	// send: the failure branch, what is kept, and the return
	if fd := methods["send"]; fd == nil {
		add(tracerFailRun, nil, "the method send is missing")
	} else if fd.Body != nil {
		var failIf *ast.IfStmt
		inspects := 0
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt:
				if str(x.Cond) == "f.failure" {
					failIf = x
				}
			case *ast.CallExpr:
				if str(x.Fun) == "inspectEvent" {
					inspects++
				}
			}
			return true
		})
		if inspects != 1 {
			add(tracerFailRun, fd, "name sources: send must call inspectEvent exactly once, on every event")
		}
		if failIf == nil {
			add(tracerFailRun, fd, "branch contents: send has no `if f.failure` branch")
		} else {
			want := []string{
				"sr.FailureEvent = true",
				"sr.Class, sr.Code, sr.Type = ClassFailureEvent, f.code, f.typ",
				"stopErr = failureStop(sr, f.code, f.typ)",
				"break",
			}
			var got []string
			for _, s := range failIf.Body.List {
				got = append(got, tracerFailStmt(s))
			}
			if !reflect.DeepEqual(got, want) {
				add(tracerFailRun, failIf, "branch contents: the failure branch of send is not exactly: set the flag, set the class and the two bounded words, set the stop error, end the read")
			}
			// nothing of the event is kept before the branch: the collector and the
			// capture buffer are fed after it
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch str(c.Fun) {
				case "col.add", "writeEvent", "raw.Len":
					if c.Pos() < failIf.End() {
						add(tracerFailRun, c, "nothing kept: the collector or the capture buffer is fed before the failure branch: a failure event, or anything after it, would be kept")
					}
				}
				return true
			})
		}
		// code and type: assigned only from a status error or the failure branch
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, l := range as.Lhs {
				if sel, ok := l.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Code" || sel.Sel.Name == "Type") {
					if tracerFailStmt(as) != "sr.Class, sr.Code, sr.Type = ClassFailureEvent, f.code, f.typ" {
						add(tracerFailRun, as, "branch contents: a code or type is written in send other than by the failure branch")
					}
				}
			}
			return true
		})
		// the return
		last := fd.Body.List[len(fd.Body.List)-1]
		if r, ok := last.(*ast.ReturnStmt); !ok || len(r.Results) != 2 || str(r.Results[0]) != "sr" || str(r.Results[1]) != "stopErr" {
			add(tracerFailRun, fd, "send return: send does not end by returning (sr, stopErr)")
		}
	}
	// the code and type of a status error (classify) are the other writers
	for _, pf := range parsed {
		ast.Inspect(pf.f, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != len(as.Rhs) {
				return true
			}
			for i, l := range as.Lhs {
				sel, ok := l.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Code" && sel.Sel.Name != "Type") || str(sel.X) != "sr" {
					continue
				}
				switch str(as.Rhs[i]) {
				case "se.Code", "se.Type", "f.code", "f.typ":
				default:
					add(pf.rel, as, "branch contents: a result's code or type is assigned from "+str(as.Rhs[i])+": only a status error's bounded fields or the failure branch's two words")
				}
			}
			return true
		})
	}
	return hits, nil
}

// tracerFailStmt renders the simple statements the gate compares.
func tracerFailStmt(s ast.Stmt) string {
	switch x := s.(type) {
	case *ast.AssignStmt:
		var l, r []string
		for _, e := range x.Lhs {
			l = append(l, types.ExprString(e))
		}
		for _, e := range x.Rhs {
			r = append(r, types.ExprString(e))
		}
		return strings.Join(l, ", ") + " " + x.Tok.String() + " " + strings.Join(r, ", ")
	case *ast.BranchStmt:
		return x.Tok.String()
	case *ast.ReturnStmt:
		var r []string
		for _, e := range x.Results {
			r = append(r, types.ExprString(e))
		}
		return "return " + strings.Join(r, ", ")
	case *ast.ExprStmt:
		return types.ExprString(x.X)
	}
	return "?"
}

// tracerFailFuncOf names the top-level function of f that holds n, or "".
func tracerFailFuncOf(f *ast.File, n ast.Node) string {
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Pos() <= n.Pos() && n.End() <= fd.End() {
			return fd.Name.Name
		}
	}
	return ""
}
