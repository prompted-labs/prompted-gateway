package gates

import (
	"go/ast"
	"go/token"
	"reflect"
	"strconv"
	"strings"
)

// The tracer ping-body gate: the body of the second ping. The ping phase of the
// live runner may send one alternative hello. This gate pins its shape in the
// tracer, where it is built, so the body cannot gain a key, an instruction string,
// a tool or a client-naming word without a gate going red. Each rule below is the
// label its hits carry:
//
//	body function    PingBodyLite is declared once, in tracer/body.go, as func(model
//	                 string) ([]byte, error); its body is an empty-model check and one
//	                 return of json.Marshal over a liteBody literal; its only string
//	                 literals are the four item words (message, input_text, developer,
//	                 user) and the empty string of the check; body.go imports
//	                 encoding/json and errors only, so the function can do no I/O;
//	body structs     the structs liteBody, liteMessage, liteContent and liteReasoning have
//	                 exactly the pinned fields, types and json tags, in wire order: the key
//	                 set is exact, with no instructions and no tools;
//	developer text   the developer text is the string constant liteDeveloperText: one
//	                 literal, printable ASCII, at most 160 bytes, free of any vendor or
//	                 client word;
//	body values      the literal's values are the pinned ones: stream true, store false,
//	                 parallel_tool_calls false, tool_choice and reasoning from their
//	                 constants (auto, low, auto), include exactly the one reasoning key,
//	                 and an input of two messages (developer with the developer text, user
//	                 with the hello prompt);
//	call sites       PingBodyLite is called exactly once in the module's shipped source,
//	                 in tracer/cases.go (the case table); the live runner builds no body
//	                 and names no body function (RunLiveRunnerGate denies it there).
//
// Syntactic only: it reads the tracer's source, not what the backend answers.
const (
	// liteBodyDir is the tracer package's directory.
	liteBodyDir   = "internal/upstream/chatgpt/tracer/"
	liteBodyFile  = liteBodyDir + "body.go"
	liteBodyCases = liteBodyDir + "cases.go"
	liteBodyFunc  = "PingBodyLite"
)

// liteBodyStructs are the pinned structs: field name, type, json tag, in order.
var liteBodyStructs = map[string][][3]string{
	"liteBody": {
		{"Model", "string", "model"}, {"Stream", "bool", "stream"}, {"Input", "[]liteMessage", "input"},
		{"ToolChoice", "string", "tool_choice"}, {"ParallelToolCalls", "bool", "parallel_tool_calls"},
		{"Reasoning", "liteReasoning", "reasoning"}, {"Store", "bool", "store"}, {"Include", "[]string", "include"},
	},
	"liteMessage":   {{"Type", "string", "type"}, {"Role", "string", "role"}, {"Content", "[]liteContent", "content"}},
	"liteContent":   {{"Type", "string", "type"}, {"Text", "string", "text"}},
	"liteReasoning": {{"Effort", "string", "effort"}, {"Summary", "string", "summary"}},
}

// liteBodyConsts are the constants the literal must take its values from, with the
// string each must hold.
var liteBodyConsts = map[string]string{
	"liteToolChoice": "auto", "defaultEffort": "low", "liteSummary": "auto",
	"includeReasoning": Join("reasoning.encrypted", "_content"), "promptHello": "hello",
}

// liteBodyWords are vendor and client words the developer text may not hold,
// assembled at run time (the self-match rule, see doc.go).
func liteBodyWords() []string {
	return []string{Join("co", "dex"), Join("open", "ai"), Join("chat", "gpt"), Join("cl", "aude"), Join("anthr", "opic"), "client", "originator", "version", "lite"}
}

// liteBodyItemWords are the only string literals the body function may hold.
var liteBodyItemWords = map[string]bool{"message": true, "input_text": true, "developer": true, "user": true}

// RunTracerLiteBodyGate checks the tracer's ping body. It is fail-closed: a missing
// function, struct or constant is a hit.
func RunTracerLiteBodyGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(rel string) bool { return strings.HasSuffix(rel, ".go") })
	if err != nil {
		return nil, err
	}
	var hits []Hit
	addAt := func(rel string, pos token.Pos, what string) {
		line := 0
		if pos.IsValid() {
			line = fset.Position(pos).Line
		}
		hits = append(hits, Hit{File: rel, N: line, Text: "tracer ping body: " + what})
	}
	consts := map[string]string{}
	var fn *ast.FuncDecl
	var fnFile string
	var bodyFile *ast.File
	structs := map[string]*ast.StructType{}
	calls := map[string]int{}
	tracerSeen := 0
	for _, pf := range parsed {
		inTracer := strings.HasPrefix(pf.rel, liteBodyDir)
		if inTracer {
			tracerSeen++
		}
		if pf.rel == liteBodyFile {
			bodyFile = pf.f
		}
		for _, d := range pf.f.Decls {
			switch x := d.(type) {
			case *ast.GenDecl:
				if !inTracer {
					continue
				}
				for _, sp := range x.Specs {
					switch v := sp.(type) {
					case *ast.ValueSpec:
						if x.Tok != token.CONST {
							continue
						}
						for i, nm := range v.Names {
							if i < len(v.Values) {
								if s, ok := stringLit(v.Values[i]); ok {
									consts[nm.Name] = s
								}
							}
						}
					case *ast.TypeSpec:
						if st, ok := v.Type.(*ast.StructType); ok {
							if _, pinned := liteBodyStructs[v.Name.Name]; pinned {
								if structs[v.Name.Name] != nil {
									addAt(pf.rel, v.Pos(), "body structs: "+v.Name.Name+" is declared twice")
								}
								structs[v.Name.Name] = st
							}
						}
					}
				}
			case *ast.FuncDecl:
				if x.Name.Name == liteBodyFunc {
					if fn != nil {
						addAt(pf.rel, x.Pos(), "body function: "+liteBodyFunc+" is declared twice")
					}
					fn, fnFile = x, pf.rel
				}
			}
		}
		// call sites in the whole module
		ast.Inspect(pf.f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := ""
			switch f := c.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name = f.Sel.Name
			}
			if name == liteBodyFunc {
				calls[pf.rel]++
				if pf.rel != liteBodyCases {
					addAt(pf.rel, c.Pos(), "call sites: "+liteBodyFunc+" is called outside the tracer's case table (tracer/cases.go)")
				}
			}
			return true
		})
	}
	if tracerSeen == 0 {
		addAt(liteBodyDir, token.NoPos, "the tracer source was not found: the gate scanned nothing")
		return hits, nil
	}
	if calls[liteBodyCases] != 1 {
		addAt(liteBodyCases, token.NoPos, "call sites: "+liteBodyFunc+" must be called exactly once in the case table")
	}
	if fn == nil {
		addAt(liteBodyFile, token.NoPos, "body function: "+liteBodyFunc+" is missing")
		return hits, nil
	}
	if fnFile != liteBodyFile {
		addAt(fnFile, fn.Pos(), "body function: "+liteBodyFunc+" is declared outside tracer/body.go")
	}
	if bodyFile != nil {
		for _, imp := range bodyFile.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p != "encoding/json" && p != "errors" {
				addAt(fnFile, imp.Pos(), "body function: body.go imports "+p+": the body function may do no I/O")
			}
		}
	}
	// body function: signature and shape
	if fn.Recv != nil || fn.Type.Params == nil || len(fn.Type.Params.List) != 1 || len(fn.Type.Params.List[0].Names) != 1 ||
		exprStr(fn.Type.Params.List[0].Type) != "string" || fn.Type.Results == nil || len(fn.Type.Results.List) != 2 ||
		exprStr(fn.Type.Results.List[0].Type) != "[]byte" || exprStr(fn.Type.Results.List[1].Type) != "error" {
		addAt(fnFile, fn.Pos(), "body function: "+liteBodyFunc+" is not func(model string) ([]byte, error)")
	}
	var lit *ast.CompositeLit
	if fn.Body == nil || len(fn.Body.List) != 2 {
		addAt(fnFile, fn.Pos(), "body function: "+liteBodyFunc+" is not an empty-model check and one return")
	} else {
		ifs, ok1 := fn.Body.List[0].(*ast.IfStmt)
		ret, ok2 := fn.Body.List[1].(*ast.ReturnStmt)
		if !ok1 || ifs.Init != nil || ifs.Else != nil || exprStr(ifs.Cond) != `model == ""` {
			addAt(fnFile, fn.Pos(), "body function: the first statement is not the empty-model check")
		}
		if !ok2 || len(ret.Results) != 1 {
			addAt(fnFile, fn.Pos(), "body function: the last statement is not `return json.Marshal(liteBody{...})`")
		} else if c, ok := ret.Results[0].(*ast.CallExpr); !ok || exprStr(c.Fun) != "json.Marshal" || len(c.Args) != 1 {
			addAt(fnFile, ret.Pos(), "body function: the return is not json.Marshal over one value")
		} else if l, ok := c.Args[0].(*ast.CompositeLit); !ok || exprStr(l.Type) != "liteBody" {
			addAt(fnFile, ret.Pos(), "body function: json.Marshal is not given a liteBody literal")
		} else {
			lit = l
		}
		if ok1 {
			ast.Inspect(ifs.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					addAt(fnFile, c.Pos(), "body function: a call inside the empty-model check")
				}
				return true
			})
		}
	}
	calledJSON := 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if s, ok := stringLit(x); !ok || (s != "" && !liteBodyItemWords[s]) {
					addAt(fnFile, x.Pos(), "body function: a string literal other than the four item words in the body function")
				}
			}
		case *ast.CallExpr:
			if exprStr(x.Fun) == "json.Marshal" {
				calledJSON++
			} else if _, isType := x.Fun.(*ast.ArrayType); !isType {
				addAt(fnFile, x.Pos(), "body function: a call other than json.Marshal in the body function")
			}
		case *ast.FuncLit, *ast.GoStmt, *ast.DeferStmt:
			addAt(fnFile, n.Pos(), "body function: a function literal, go or defer in the body function")
		}
		return true
	})
	if calledJSON != 1 {
		addAt(fnFile, fn.Pos(), "body function: json.Marshal must be called exactly once")
	}
	// body structs: the pinned structs
	for name, want := range liteBodyStructs {
		st := structs[name]
		if st == nil {
			addAt(liteBodyFile, token.NoPos, "body structs: the struct "+name+" is missing")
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
				addAt(liteBodyFile, f.Pos(), "body structs: "+name+" has an embedded or grouped field")
				continue
			}
			got = append(got, [3]string{f.Names[0].Name, exprStr(f.Type), tag})
		}
		if !reflect.DeepEqual(got, want) {
			addAt(liteBodyFile, st.Pos(), "body structs: "+name+" does not have exactly the pinned fields, types and json tags in order")
		}
	}
	// developer text: the constant and its limits
	dev, ok := consts["liteDeveloperText"]
	switch {
	case !ok:
		addAt(liteBodyFile, token.NoPos, "developer text: the constant liteDeveloperText is missing or is not one string literal")
	default:
		if len(dev) == 0 || len(dev) > 160 {
			addAt(liteBodyFile, token.NoPos, "developer text: the developer text is not 1 to 160 bytes")
		}
		for i := 0; i < len(dev); i++ {
			if dev[i] < 0x20 || dev[i] > 0x7e {
				addAt(liteBodyFile, token.NoPos, "developer text: the developer text is not printable ASCII")
				break
			}
		}
		low := strings.ToLower(dev)
		for _, w := range liteBodyWords() {
			if strings.Contains(low, w) {
				addAt(liteBodyFile, token.NoPos, "developer text: the developer text holds a vendor or client word")
			}
		}
	}
	for name, want := range liteBodyConsts {
		if v, ok := consts[name]; !ok || v != want {
			addAt(liteBodyFile, token.NoPos, "body values: the constant "+name+" is missing or does not hold its pinned value")
		}
	}
	// body values: the values the literal sets
	if lit != nil {
		checkLiteral(lit, addAt, fnFile)
	}
	return hits, nil
}

func exprStr(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprStr(x.X) + "." + x.Sel.Name
	case *ast.ArrayType:
		if x.Len != nil {
			return "[...]" + exprStr(x.Elt)
		}
		return "[]" + exprStr(x.Elt)
	case *ast.BasicLit:
		return x.Value
	case *ast.CallExpr:
		return exprStr(x.Fun) + "(...)"
	case *ast.BinaryExpr:
		return exprStr(x.X) + " " + x.Op.String() + " " + exprStr(x.Y)
	}
	return "?"
}

// checkLiteral checks the values of the liteBody literal.
func checkLiteral(lit *ast.CompositeLit, addAt func(string, token.Pos, string), rel string) {
	fields := map[string]ast.Expr{}
	var order []string
	for _, e := range lit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			addAt(rel, e.Pos(), "body values: the liteBody literal has a positional field")
			continue
		}
		k := exprStr(kv.Key)
		if _, dup := fields[k]; dup {
			addAt(rel, e.Pos(), "body values: the field "+k+" is set twice")
		}
		fields[k] = kv.Value
		order = append(order, k)
	}
	for _, f := range liteBodyStructs["liteBody"] {
		if _, ok := fields[f[0]]; !ok {
			addAt(rel, lit.Pos(), "body values: the field "+f[0]+" is not set in the literal")
		}
	}
	for _, k := range order {
		known := false
		for _, f := range liteBodyStructs["liteBody"] {
			known = known || f[0] == k
		}
		if !known {
			addAt(rel, lit.Pos(), "body values: the literal sets the unknown field "+k)
		}
	}
	ident := func(name, want string) {
		if e, ok := fields[name]; ok && exprStr(e) != want {
			addAt(rel, e.Pos(), "body values: "+name+" is not "+want)
		}
	}
	ident("Model", "model")
	ident("Stream", "true")
	ident("ParallelToolCalls", "false")
	ident("Store", "false")
	ident("ToolChoice", "liteToolChoice")
	if e, ok := fields["Include"]; ok {
		cl, isLit := e.(*ast.CompositeLit)
		if !isLit || exprStr(cl.Type) != "[]string" || len(cl.Elts) != 1 || exprStr(cl.Elts[0]) != "includeReasoning" {
			addAt(rel, e.Pos(), "body values: include is not exactly []string{includeReasoning}")
		}
	}
	if e, ok := fields["Reasoning"]; ok {
		cl, isLit := e.(*ast.CompositeLit)
		okR := isLit && exprStr(cl.Type) == "liteReasoning" && len(cl.Elts) == 2
		if okR {
			for i, want := range [][2]string{{"Effort", "defaultEffort"}, {"Summary", "liteSummary"}} {
				kv, isKV := cl.Elts[i].(*ast.KeyValueExpr)
				if !isKV || exprStr(kv.Key) != want[0] || exprStr(kv.Value) != want[1] {
					okR = false
				}
			}
		}
		if !okR {
			addAt(rel, e.Pos(), "body values: reasoning is not liteReasoning{Effort: defaultEffort, Summary: liteSummary}")
		}
	}
	if e, ok := fields["Input"]; ok {
		cl, isLit := e.(*ast.CompositeLit)
		if !isLit || exprStr(cl.Type) != "[]liteMessage" || len(cl.Elts) != 2 {
			addAt(rel, e.Pos(), "body values: input is not exactly two liteMessage items")
			return
		}
		for i, want := range [][2]string{{"developer", "liteDeveloperText"}, {"user", "promptHello"}} {
			if !liteBodyMessageOK(cl.Elts[i], want[0], want[1]) {
				addAt(rel, cl.Elts[i].Pos(), "body values: input item "+strconv.Itoa(i+1)+" is not the "+want[0]+" message with "+want[1])
			}
		}
	}
}

// liteBodyMessageOK reports whether e is {Type: "message", Role: <role>, Content:
// []liteContent{{Type: "input_text", Text: <text>}}}, with the elided or explicit
// element type.
func liteBodyMessageOK(e ast.Expr, role, text string) bool {
	cl, ok := e.(*ast.CompositeLit)
	if !ok || len(cl.Elts) != 3 {
		return false
	}
	get := func(i int, key string) ast.Expr {
		kv, ok := cl.Elts[i].(*ast.KeyValueExpr)
		if !ok || exprStr(kv.Key) != key {
			return nil
		}
		return kv.Value
	}
	typ, r, c := get(0, "Type"), get(1, "Role"), get(2, "Content")
	if typ == nil || r == nil || c == nil {
		return false
	}
	if s, ok := stringLit(typ); !ok || s != "message" {
		return false
	}
	if s, ok := stringLit(r); !ok || s != role {
		return false
	}
	cc, ok := c.(*ast.CompositeLit)
	if !ok || exprStr(cc.Type) != "[]liteContent" || len(cc.Elts) != 1 {
		return false
	}
	in, ok := cc.Elts[0].(*ast.CompositeLit)
	if !ok || len(in.Elts) != 2 {
		return false
	}
	kt, ok1 := in.Elts[0].(*ast.KeyValueExpr)
	kx, ok2 := in.Elts[1].(*ast.KeyValueExpr)
	if !ok1 || !ok2 || exprStr(kt.Key) != "Type" || exprStr(kx.Key) != "Text" {
		return false
	}
	if s, ok := stringLit(kt.Value); !ok || s != "input_text" {
		return false
	}
	return exprStr(kx.Value) == text
}
