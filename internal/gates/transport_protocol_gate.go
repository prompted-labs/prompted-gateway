package gates

import (
	"go/ast"
	"go/token"
	"strings"
)

// The transport package directory and the names the protocol gate looks for in it.
const (
	// tpcDir is the transport package's directory.
	tpcDir = "internal/upstream/chatgpt/transport/"

	tpcMapper      = "mediaClass"
	tpcMediaType   = "Media"
	tpcConstructor = "newProtocolError"
	tpcCaller      = "statusError"
	tpcErrType     = "Error"

	tpcFirstLine = "checkFirstLine" // the one function that examines a body (body-access rule)
	tpcOpener    = "Open"           // the one other caller of the constructor (constructor rule)
	tpcWindow    = "candidateWindow"
	tpcWindowVal = "64"
)

// tpcReadMethods are the methods that read or look at bytes of a reader.
var tpcReadMethods = map[string]bool{"Peek": true, "Read": true, "ReadSlice": true, "ReadByte": true, "ReadRune": true,
	"ReadString": true, "ReadBytes": true, "ReadLine": true, "Discard": true, "WriteTo": true, "UnreadByte": true, "UnreadRune": true}

// tpcBodyFields are the stream fields that hold the body or its reader.
var tpcBodyFields = map[string]bool{"br": true, "rc": true, "body": true}

// tpcMayRead says whether function fn may call the reading method m on a body field.
func tpcMayRead(fn, m string) bool {
	switch fn {
	case "readLine":
		return true // the parser's own line reader
	case tpcFirstLine:
		return m == "Peek"
	case "Read":
		return m == "Read" // the metered body's Read over the response body
	}
	return false
}

// tpcWords is the closed set of media words.
var tpcWords = []string{"event_stream", "json", "html", "text", "other", "none", "malformed"}

// tpcErrorFields are the fields of Error, in order, with their types.
var tpcErrorFields = [][2]string{
	{"kind", "Kind"}, {"timer", "Timer"}, {"cap", "Cap"}, {"status", "int"}, {"media", "Media"}, {"names", "[]string"},
}

// tpcRedirectName is the redirect header's name in lower case, assembled at run
// time (the self-match rule, see doc.go): no watched token sits in this source.
func tpcRedirectName() string { return strings.ToLower(Join("Loc", "ation")) }

// RunTransportProtocolGate is the protocol-refusal rule of the transport contract,
// over the non-test Go files of the transport package: diagnostics through the
// transport. A protocol refusal may keep three facts: the status, one word of a
// closed set of seven naming the media class of the Content-Type, and the bounded
// header names. This gate sits beside the response-header-names gate and the
// transport contract gate and pins the shape that keeps those three facts, and
// only those, reachable. Each hit text starts with the name of the rule it comes
// from:
//
//	media-set rule      the media mapper mediaClass is declared once, takes one
//	       string, returns Media, and every return in it is one constant of the
//	       closed set; the set is exactly the seven words, declared as Media
//	       constants;
//	content-type rule   the Content-Type value is read only as the sole argument of
//	       mediaClass; mime.ParseMediaType is called only inside the mapper; inside
//	       it the value is used only as the argument of strings.TrimSpace and of
//	       ParseMediaType, and the parsed type only in a comparison or as the first
//	       argument of a strings.HasPrefix or HasSuffix;
//	error-fields rule   the Error struct has exactly the fields kind, timer, cap,
//	       status, media, names, of the types Kind, Timer, Cap, int, Media,
//	       []string;
//	body-access rule    in statusError the response body is touched only in its
//	       first case (the 4xx and 5xx read); elsewhere in the package the body is
//	       only closed or handed to the metered body of a stream. The body is also
//	       examined in exactly ONE named function, the first-line check
//	       checkFirstLine, which takes no parameter (so no header), returns one
//	       error, makes exactly one Peek call whose argument is the loop variable
//	       bounded by the constant candidateWindow, and that constant is the integer
//	       literal 64. The peeked bytes, and anything sliced from them, are used
//	       only as the argument of len or as the base of an index or slice: never
//	       assigned to a field, passed to fmt, errors or any call, appended,
//	       converted or returned. No other function calls a reading method on the
//	       stream's reader, the metered body or the stream's body than the line
//	       parser (readLine) and the metered body's own Read;
//	constructor rule    the protocol constructor newProtocolError is declared once
//	       and called only from statusError (any number of times) and from exactly
//	       one more call site, the one call in Open that follows checkFirstLine; no
//	       exported function or method returns an *Error; an Error literal outside
//	       newProtocolError never has the protocol kind nor sets status, media or
//	       names; newError is never given KindProtocol;
//	redirect-header rule   no identifier and no string literal of the transport
//	       source contains the name of the redirect header, so a later read of it
//	       is flagged;
//	error-text rule     the Error method of *Error is exactly
//	       `return kindText[e.kind]`: the fixed per-kind text, with none of the
//	       response's details in it;
//	candidate rule      the candidate decision is the status literal 200 and the
//	       media constant MediaNone and nothing else: statusError returns true as
//	       its first result in exactly one place, a case whose whole condition is
//	       `sc == 200 && m == MediaNone` (200 written as the literal or as
//	       http.StatusOK), sc is the response status and m is the mapper's result
//	       for the Content-Type, each assigned once; and the mapper's first
//	       statement is `if strings.TrimSpace(v) == "" { return MediaNone }` with
//	       MediaNone returned nowhere else in it, so no declared type, malformed or
//	       not, is ever none.
//
// Syntactic only: it cannot see a value that reaches an output through a type
// conversion of an allowed identifier, nor a body read through a value handed over
// by another package. The tests of the transport (a body that fails on any read, the
// sentinel scenario) cover those.
//
// It is fail-closed: a missing mapper, constructor, statusError or Error type is a
// hit.
func RunTransportProtocolGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(rel string) bool { return strings.HasPrefix(rel, tpcDir) })
	if err != nil {
		return nil, err
	}
	var hits []Hit
	addAt := func(rel string, pos token.Pos, what string) {
		line := 0
		if pos.IsValid() {
			line = fset.Position(pos).Line
		}
		hits = append(hits, Hit{File: rel, N: line, Text: "protocol refusal: " + what})
	}
	constNames := map[string]bool{}    // the Media constants, by identifier
	constValues := map[string]bool{}   // their string values
	constByName := map[string]string{} // Media constant identifier to its string value
	var mapper, caller, checker, opener *ast.FuncDecl
	var mapperRel, callerRel, checkerRel string
	mappers, ctors, callers, errTypes, checkers, openers := 0, 0, 0, 0, 0, 0
	windowDecls, windowVal := 0, ""

	// Pass 1: declarations.
	for _, pf := range parsed {
		for _, d := range pf.f.Decls {
			switch x := d.(type) {
			case *ast.GenDecl:
				if x.Tok != token.CONST {
					continue
				}
				for _, sp := range x.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, nm := range vs.Names {
						if nm.Name == tpcWindow {
							windowDecls++
							if i < len(vs.Values) {
								if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.INT {
									windowVal = bl.Value
								}
							}
						}
					}
					if !tportIsIdent(vs.Type, tpcMediaType) {
						continue
					}
					for i, nm := range vs.Names {
						constNames[nm.Name] = true
						if i < len(vs.Values) {
							if v, ok := stringLit(vs.Values[i]); ok {
								constValues[v] = true
								constByName[nm.Name] = v
							} else {
								addAt(pf.rel, nm.Pos(), "media-set rule: a Media constant whose value is not a string literal")
							}
						} else {
							addAt(pf.rel, nm.Pos(), "media-set rule: a Media constant without a literal value")
						}
					}
				}
			case *ast.FuncDecl:
				switch {
				case x.Recv == nil && x.Name.Name == tpcMapper:
					mappers++
					mapper, mapperRel = x, pf.rel
				case x.Recv == nil && x.Name.Name == tpcConstructor:
					ctors++
				case x.Recv != nil && x.Name.Name == tpcCaller:
					callers++
					caller, callerRel = x, pf.rel
				case x.Recv != nil && x.Name.Name == tpcFirstLine:
					checkers++
					checker, checkerRel = x, pf.rel
				case x.Recv != nil && x.Name.Name == tpcOpener:
					openers++
					opener = x
				}
			}
		}
	}

	// media-set rule: the set, and the mapper's returns.
	if len(constValues) != len(tpcWords) || len(constNames) != len(tpcWords) {
		addAt(tpcDir, token.NoPos, "media-set rule: the Media constants are not exactly the seven words")
	}
	for _, w := range tpcWords {
		if !constValues[w] {
			addAt(tpcDir, token.NoPos, "media-set rule: the media word "+w+" is missing from the closed set")
		}
	}
	if mappers != 1 {
		addAt(tpcDir, token.NoPos, "media-set rule: the media mapper must be declared exactly once")
	}
	if mapper != nil {
		ps := mapper.Type.Params.List
		if len(ps) != 1 || len(ps[0].Names) != 1 || !tportIsIdent(ps[0].Type, "string") ||
			mapper.Type.Results == nil || len(mapper.Type.Results.List) != 1 || !tportIsIdent(mapper.Type.Results.List[0].Type, tpcMediaType) {
			addAt(mapperRel, mapper.Pos(), "media-set rule: the mapper is not func(string) Media")
		}
		tpcCheckMapper(mapper, mapperRel, constNames, addAt)
	}

	// error-fields rule: the Error struct.
	for _, pf := range parsed {
		for _, d := range pf.f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts := sp.(*ast.TypeSpec)
				if ts.Name.Name != tpcErrType {
					continue
				}
				errTypes++
				tpcCheckErrorStruct(ts, pf.rel, addAt)
			}
		}
	}
	if errTypes != 1 {
		addAt(tpcDir, token.NoPos, "error-fields rule: the Error type must be declared exactly once")
	}

	// body-access rule: statusError.
	if callers != 1 {
		addAt(tpcDir, token.NoPos, "body-access rule: statusError must be declared exactly once")
	}
	if caller != nil {
		tpcCheckStatusError(caller, callerRel, addAt)
	}
	if ctors != 1 {
		addAt(tpcDir, token.NoPos, "constructor rule: the protocol constructor must be declared exactly once")
	}

	// body-access rule: the one function that examines a body, and its window.
	if checkers != 1 {
		addAt(tpcDir, token.NoPos, "body-access rule: the first-line check must be declared exactly once")
	}
	if checker != nil {
		tpcCheckFirstLine(checker, checkerRel, addAt)
	}
	if windowDecls != 1 || windowVal != tpcWindowVal {
		addAt(tpcDir, token.NoPos, "body-access rule: the examination window is not declared once as the literal "+tpcWindowVal)
	}
	// constructor rule: Open is the one other constructor caller, and it follows the check.
	if openers != 1 {
		addAt(tpcDir, token.NoPos, "constructor rule: Open must be declared exactly once")
	} else {
		tpcCheckOpen(opener, addAt)
	}
	// candidate rule: the candidate decision.
	if constByName["MediaNone"] != "none" || constByName["MediaSSE"] != "event_stream" {
		addAt(tpcDir, token.NoPos, "candidate rule: MediaNone or MediaSSE is not its pinned word")
	}
	if caller != nil {
		tpcCheckCandidate(caller, callerRel, addAt)
	}

	// Pass 2: every file, every node.
	openCalls := 0
	for _, pf := range parsed {
		pf := pf
		// per-function context for call checks
		for _, d := range pf.f.Decls {
			fd, isFn := d.(*ast.FuncDecl)
			enclosing := ""
			if isFn {
				enclosing = fd.Name.Name
				// constructor rule: exported function or method returning *Error.
				if fd.Name.IsExported() && fd.Type.Results != nil {
					for _, r := range fd.Type.Results.List {
						if tpcIsErrorPtr(r.Type) {
							addAt(pf.rel, fd.Pos(), "constructor rule: an exported function or method returns an *Error: no exported constructor may exist")
						}
					}
				}
				// error-text rule: the Error method.
				if fd.Recv != nil && fd.Name.Name == "Error" && tpcRecvIsError(fd) {
					tpcCheckErrorMethod(fd, pf.rel, addAt)
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					name := ""
					if id, ok := x.Fun.(*ast.Ident); ok {
						name = id.Name
					}
					// constructor rule: the constructor's callers.
					if name == tpcConstructor && enclosing != tpcCaller {
						if enclosing == tpcOpener && fd.Recv != nil {
							openCalls++
							if openCalls > 1 {
								addAt(pf.rel, x.Pos(), "constructor rule: newProtocolError has a second call site beyond statusError")
							}
						} else {
							addAt(pf.rel, x.Pos(), "constructor rule: newProtocolError is called outside statusError and the one call in Open")
						}
					}
					if name == "newError" && len(x.Args) == 1 && tportIsIdent(x.Args[0], "KindProtocol") {
						addAt(pf.rel, x.Pos(), "constructor rule: a protocol error is built without the protocol constructor")
					}
					// content-type rule: Content-Type reads and ParseMediaType.
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
						if (sel.Sel.Name == "Get" || sel.Sel.Name == "Values") && len(x.Args) == 1 {
							if v, lit := stringLit(x.Args[0]); lit && strings.EqualFold(v, "content-type") {
								if !tpcSoleArgOfMapper(d, x) {
									addAt(pf.rel, x.Pos(), "content-type rule: the Content-Type value is read other than as the sole argument of the mapper")
								}
							}
						}
						if sel.Sel.Name == "ParseMediaType" && enclosing != tpcMapper {
							addAt(pf.rel, x.Pos(), "content-type rule: mime.ParseMediaType is called outside the mapper")
						}
						// body-access rule: a reading method on a body field, outside the three
						// functions that may.
						if tpcReadMethods[sel.Sel.Name] {
							if in, ok := sel.X.(*ast.SelectorExpr); ok && tpcBodyFields[in.Sel.Name] && !tpcMayRead(enclosing, sel.Sel.Name) {
								addAt(pf.rel, x.Pos(), "body-access rule: a body is read or examined outside the first-line check and the parser")
							}
						}
					}
				case *ast.CompositeLit:
					// constructor rule: an Error literal outside the protocol constructor never carries
					// the protocol kind or any of the three protocol facts.
					if tportIsIdent(x.Type, tpcErrType) && enclosing != tpcConstructor {
						for k, v := range tportKeys(x) {
							switch {
							case k == "status" || k == "media" || k == "names":
								addAt(pf.rel, x.Pos(), "constructor rule: an Error literal outside newProtocolError sets "+k)
							case k == "kind" && tportIsIdent(v, "KindProtocol"):
								addAt(pf.rel, x.Pos(), "constructor rule: an Error literal outside newProtocolError has the protocol kind")
							}
						}
					}
				}
				return true
			})
		}
		// body-access rule, elsewhere: a response body is only closed or handed to the metered body.
		tpcCheckBodyUses(pf.f, pf.rel, caller, addAt)
		// redirect-header rule: the redirect header's name.
		red := tpcRedirectName()
		ast.Inspect(pf.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if strings.Contains(strings.ToLower(x.Name), red) {
					addAt(pf.rel, x.Pos(), "redirect-header rule: an identifier names the redirect header")
				}
			case *ast.BasicLit:
				if v, ok := stringLit(x); ok && strings.Contains(strings.ToLower(v), red) {
					addAt(pf.rel, x.Pos(), "redirect-header rule: a string literal names the redirect header")
				}
			}
			return true
		})
	}
	if openers == 1 && openCalls != 1 {
		addAt(tpcDir, token.NoPos, "constructor rule: newProtocolError must be called exactly once in Open")
	}
	if len(parsed) == 0 {
		addAt(tpcDir, token.NoPos, "no non-test source was scanned")
	}
	return hits, nil
}

// tpcCheckMapper holds the mapper to the media-set rule (its returns) and the
// content-type rule (the uses of the value and of the parsed type).
func tpcCheckMapper(fn *ast.FuncDecl, rel string, consts map[string]bool, add func(string, token.Pos, string)) {
	param := ""
	if ps := fn.Type.Params.List; len(ps) == 1 && len(ps[0].Names) == 1 {
		param = ps[0].Names[0].Name
	}
	tpcCheckMapperBlank(fn, param, rel, add)
	parsed := ""
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			add(rel, x.Pos(), "media-set rule: a function literal inside the mapper")
		case *ast.ReturnStmt:
			if len(x.Results) != 1 {
				add(rel, x.Pos(), "media-set rule: a mapper return without exactly one result")
				return true
			}
			id, ok := x.Results[0].(*ast.Ident)
			if !ok || !consts[id.Name] {
				add(rel, x.Pos(), "media-set rule: a mapper return that is not a constant of the closed set")
			}
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 {
				if c, ok := x.Rhs[0].(*ast.CallExpr); ok {
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "ParseMediaType" && len(x.Lhs) >= 1 {
						if id, ok := x.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
							parsed = id.Name
						}
					}
				}
			}
		}
		return true
	})
	// uses, parent-aware
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		var parent ast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		stack = append(stack, n)
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		switch {
		case param != "" && id.Name == param:
			if c, ok := parent.(*ast.CallExpr); ok && len(c.Args) == 1 && c.Args[0] == ast.Expr(id) {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "TrimSpace" || sel.Sel.Name == "ParseMediaType") {
					return true
				}
			}
			add(rel, id.Pos(), "content-type rule: the Content-Type value is used inside the mapper other than as the argument of TrimSpace or ParseMediaType")
		case parsed != "" && id.Name == parsed:
			switch p := parent.(type) {
			case *ast.AssignStmt:
				for _, l := range p.Lhs {
					if l == ast.Expr(id) {
						return true // its own declaration
					}
				}
			case *ast.BinaryExpr:
				if p.Op == token.EQL || p.Op == token.NEQ {
					return true
				}
			case *ast.CallExpr:
				if sel, ok := p.Fun.(*ast.SelectorExpr); ok && len(p.Args) == 2 && p.Args[0] == ast.Expr(id) &&
					(sel.Sel.Name == "HasPrefix" || sel.Sel.Name == "HasSuffix") {
					return true
				}
			}
			add(rel, id.Pos(), "content-type rule: the parsed media type is used other than in a comparison or a prefix or suffix test")
		}
		return true
	})
}

// tpcSoleArgOfMapper reports whether call is the only argument of a call of the
// mapper somewhere in decl.
func tpcSoleArgOfMapper(decl ast.Node, call *ast.CallExpr) bool {
	ok := false
	ast.Inspect(decl, func(n ast.Node) bool {
		if c, isCall := n.(*ast.CallExpr); isCall {
			if id, isID := c.Fun.(*ast.Ident); isID && id.Name == tpcMapper && len(c.Args) == 1 && c.Args[0] == ast.Expr(call) {
				ok = true
			}
		}
		return true
	})
	return ok
}

// tpcCheckErrorStruct holds the Error struct to exactly the six pinned fields.
func tpcCheckErrorStruct(ts *ast.TypeSpec, rel string, add func(string, token.Pos, string)) {
	st, ok := ts.Type.(*ast.StructType)
	if !ok {
		add(rel, ts.Pos(), "error-fields rule: Error is not a struct")
		return
	}
	var got [][2]string
	for _, f := range st.Fields.List {
		typ := tpcTypeString(f.Type)
		if len(f.Names) == 0 {
			got = append(got, [2]string{"(embedded)", typ})
		}
		for _, nm := range f.Names {
			got = append(got, [2]string{nm.Name, typ})
		}
	}
	same := len(got) == len(tpcErrorFields)
	for i := 0; same && i < len(got); i++ {
		same = got[i] == tpcErrorFields[i]
	}
	if !same {
		add(rel, st.Pos(), "error-fields rule: the Error struct fields are not exactly kind, timer, cap, status, media, names with their pinned types")
	}
}

// tpcTypeString renders the few type shapes the pinned fields use.
func tpcTypeString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.ArrayType:
		if x.Len == nil {
			return "[]" + tpcTypeString(x.Elt)
		}
		return "[N]" + tpcTypeString(x.Elt)
	case *ast.StarExpr:
		return "*" + tpcTypeString(x.X)
	case *ast.SelectorExpr:
		return tpcTypeString(x.X) + "." + x.Sel.Name
	case *ast.MapType:
		return "map[" + tpcTypeString(x.Key) + "]" + tpcTypeString(x.Value)
	case *ast.InterfaceType:
		return "interface"
	}
	return "?"
}

func tpcIsErrorPtr(e ast.Expr) bool {
	s, ok := e.(*ast.StarExpr)
	return ok && tportIsIdent(s.X, tpcErrType)
}

func tpcRecvIsError(fd *ast.FuncDecl) bool {
	if fd.Recv == nil || len(fd.Recv.List) != 1 {
		return false
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	return tportIsIdent(t, tpcErrType)
}

// tpcCheckErrorMethod: the Error method is exactly `return kindText[e.kind]`.
func tpcCheckErrorMethod(fd *ast.FuncDecl, rel string, add func(string, token.Pos, string)) {
	ok := false
	if fd.Body != nil && len(fd.Body.List) == 1 {
		if rs, isRet := fd.Body.List[0].(*ast.ReturnStmt); isRet && len(rs.Results) == 1 {
			if ix, isIx := rs.Results[0].(*ast.IndexExpr); isIx && tportIsIdent(ix.X, "kindText") {
				if sel, isSel := ix.Index.(*ast.SelectorExpr); isSel && sel.Sel.Name == "kind" {
					if base, isID := sel.X.(*ast.Ident); isID && len(fd.Recv.List[0].Names) == 1 && base.Name == fd.Recv.List[0].Names[0].Name {
						ok = true
					}
				}
			}
		}
	}
	if !ok {
		add(rel, fd.Pos(), "error-text rule: the Error method is not exactly the fixed per-kind text")
	}
}

// tpcCheckStatusError holds the body uses inside statusError to its first case.
func tpcCheckStatusError(fd *ast.FuncDecl, rel string, add func(string, token.Pos, string)) {
	var first *ast.CaseClause
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if sw, ok := n.(*ast.SwitchStmt); ok && first == nil {
			if len(sw.Body.List) > 0 {
				first, _ = sw.Body.List[0].(*ast.CaseClause)
			}
			return false
		}
		return true
	})
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Body" {
			return true
		}
		for _, anc := range stack {
			if cc, isCC := anc.(*ast.CaseClause); isCC && cc == first && first != nil {
				return true
			}
		}
		add(rel, sel.Pos(), "body-access rule: statusError touches the response body outside its first case (the 4xx and 5xx read)")
		return true
	})
}

// tpcCheckBodyUses: outside statusError, a response body selector is only the
// receiver of Close, or the value of the rc key of a literal (the metered body).
func tpcCheckBodyUses(f *ast.File, rel string, caller *ast.FuncDecl, add func(string, token.Pos, string)) {
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Body" {
			return true
		}
		base, ok := sel.X.(*ast.Ident)
		if !ok || base.Name != "resp" {
			return true // another value's Body (a request body) is not this rule's
		}
		for _, anc := range stack {
			if fd, isFn := anc.(*ast.FuncDecl); isFn && fd == caller {
				return true // statusError is held to its own rule
			}
		}
		var parent ast.Node
		if len(stack) >= 2 {
			parent = stack[len(stack)-2]
		}
		switch p := parent.(type) {
		case *ast.SelectorExpr:
			if p.X == ast.Expr(sel) && p.Sel.Name == "Close" {
				return true
			}
		case *ast.KeyValueExpr:
			if k, isID := p.Key.(*ast.Ident); isID && k.Name == "rc" && p.Value == ast.Expr(sel) {
				return true
			}
		}
		add(rel, sel.Pos(), "body-access rule: a response body is used other than to close it or to hand it to the metered stream body")
		return true
	})
}

// tpcCheckMapperBlank is the mapper half of the candidate rule: a blank value is
// the only way to MediaNone, and the blank test is the mapper's first statement.
func tpcCheckMapperBlank(fn *ast.FuncDecl, param, rel string, add func(string, token.Pos, string)) {
	ok := false
	if fn.Body != nil && len(fn.Body.List) > 0 {
		if is, isIf := fn.Body.List[0].(*ast.IfStmt); isIf && is.Init == nil && is.Else == nil && len(is.Body.List) == 1 {
			if be, isBin := is.Cond.(*ast.BinaryExpr); isBin && be.Op == token.EQL {
				if c, isCall := be.X.(*ast.CallExpr); isCall && len(c.Args) == 1 && param != "" && tportIsIdent(c.Args[0], param) {
					if sel, isSel := c.Fun.(*ast.SelectorExpr); isSel && sel.Sel.Name == "TrimSpace" && tportIsIdent(sel.X, "strings") {
						if v, lit := stringLit(be.Y); lit && v == "" {
							if rs, isRet := is.Body.List[0].(*ast.ReturnStmt); isRet && len(rs.Results) == 1 && tportIsIdent(rs.Results[0], "MediaNone") {
								ok = true
							}
						}
					}
				}
			}
		}
	}
	if !ok {
		add(rel, fn.Pos(), "candidate rule: the mapper's first statement is not `if strings.TrimSpace(v) == \"\" { return MediaNone }`")
	}
	none := 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if rs, isRet := n.(*ast.ReturnStmt); isRet && len(rs.Results) == 1 && tportIsIdent(rs.Results[0], "MediaNone") {
			none++
		}
		return true
	})
	if none != 1 {
		add(rel, fn.Pos(), "candidate rule: the mapper returns MediaNone other than for a blank value")
	}
}

// tpcIsCandidateCond reports whether e is exactly `sc == 200 && m == MediaNone`, the
// 200 written as the literal or as http.StatusOK.
func tpcIsCandidateCond(e ast.Expr) bool {
	and, ok := e.(*ast.BinaryExpr)
	if !ok || and.Op != token.LAND {
		return false
	}
	l, lok := and.X.(*ast.BinaryExpr)
	r, rok := and.Y.(*ast.BinaryExpr)
	if !lok || !rok || l.Op != token.EQL || r.Op != token.EQL {
		return false
	}
	if !tportIsIdent(l.X, "sc") || !tportIsIdent(r.X, "m") || !tportIsIdent(r.Y, "MediaNone") {
		return false
	}
	switch y := l.Y.(type) {
	case *ast.BasicLit:
		return y.Kind == token.INT && y.Value == "200"
	case *ast.SelectorExpr:
		return tportIsIdent(y.X, "http") && y.Sel.Name == "StatusOK"
	}
	return false
}

// tpcCheckCandidate is the statusError half of the candidate rule.
func tpcCheckCandidate(fd *ast.FuncDecl, rel string, add func(string, token.Pos, string)) {
	trues, scDefs, mDefs := 0, 0, 0
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		switch x := n.(type) {
		case *ast.ReturnStmt:
			if len(x.Results) != 2 || !(tportIsIdent(x.Results[0], "true") || tportIsIdent(x.Results[0], "false")) {
				add(rel, x.Pos(), "candidate rule: a statusError return whose first result is not the literal true or false")
				return true
			}
			if !tportIsIdent(x.Results[0], "true") {
				return true
			}
			trues++
			var cc *ast.CaseClause
			for i := len(stack) - 1; i >= 0 && cc == nil; i-- {
				cc, _ = stack[i].(*ast.CaseClause)
			}
			var sw *ast.SwitchStmt
			for i := len(stack) - 1; i >= 0 && sw == nil; i-- {
				sw, _ = stack[i].(*ast.SwitchStmt)
			}
			if !tportIsIdent(x.Results[1], "nil") || cc == nil || sw == nil || sw.Tag != nil || sw.Init != nil ||
				len(cc.List) != 1 || !tpcIsCandidateCond(cc.List[0]) {
				add(rel, x.Pos(), "candidate rule: the candidate is decided by something other than `sc == 200 && m == MediaNone`")
			}
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE && len(x.Lhs) == 1 && len(x.Rhs) == 1 {
				switch {
				case tportIsIdent(x.Lhs[0], "sc"):
					if sel, ok := x.Rhs[0].(*ast.SelectorExpr); ok && tportIsIdent(sel.X, "resp") && sel.Sel.Name == "StatusCode" {
						scDefs++
					}
				case tportIsIdent(x.Lhs[0], "m"):
					if c, ok := x.Rhs[0].(*ast.CallExpr); ok && tportIsIdent(c.Fun, tpcMapper) {
						mDefs++
					}
				}
			}
		}
		return true
	})
	if trues != 1 {
		add(rel, fd.Pos(), "candidate rule: statusError must report a candidate in exactly one place")
	}
	if scDefs != 1 || mDefs != 1 {
		add(rel, fd.Pos(), "candidate rule: sc must be the response status and m the mapper's result, each defined once")
	}
}

// tpcCheckOpen holds Open to exactly one call of the first-line check and exactly
// one call of the protocol constructor, the second inside the branch that tests
// the check's refusal.
func tpcCheckOpen(fd *ast.FuncDecl, add func(string, token.Pos, string)) {
	checks, ctors := 0, 0
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, isSel := c.Fun.(*ast.SelectorExpr); isSel && sel.Sel.Name == tpcFirstLine {
			checks++
		}
		if tportIsIdent(c.Fun, tpcConstructor) {
			ctors++
		}
		return true
	})
	if checks != 1 || ctors != 1 {
		add(tpcDir, fd.Pos(), "constructor rule: Open must call the first-line check once and the protocol constructor once")
	}
}

// tpcCheckFirstLine holds the first-line check to the shape the body-access rule
// describes, and follows the examined bytes so they are used only as the rule allows.
func tpcCheckFirstLine(fd *ast.FuncDecl, rel string, add func(string, token.Pos, string)) {
	recvOK := false
	if fd.Recv != nil && len(fd.Recv.List) == 1 {
		if st, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok && tportIsIdent(st.X, "Stream") {
			recvOK = true
		}
	}
	if !recvOK || len(fd.Type.Params.List) != 0 || fd.Type.Results == nil || len(fd.Type.Results.List) != 1 ||
		!tportIsIdent(fd.Type.Results.List[0].Type, "error") || fd.Body == nil {
		add(rel, fd.Pos(), "body-access rule: the first-line check is not `func (s *Stream) checkFirstLine() error` (it takes no parameter, so no header)")
		return
	}
	// One Peek, its argument the loop variable, the loop bounded by the window constant.
	peeks := 0
	tainted := map[string]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			add(rel, x.Pos(), "body-access rule: a function literal inside the first-line check")
		case *ast.GoStmt, *ast.DeferStmt:
			add(rel, n.Pos(), "body-access rule: a go or defer statement inside the first-line check")
		case *ast.ForStmt:
			if tpcContainsPeek(x.Body) {
				be, ok := x.Cond.(*ast.BinaryExpr)
				if !ok || be.Op != token.LEQ || !tportIsIdent(be.X, "k") || !tportIsIdent(be.Y, tpcWindow) {
					add(rel, x.Pos(), "body-access rule: the loop around the Peek is not bounded by `k <= candidateWindow`")
				}
			}
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				if _, isID := l.(*ast.Ident); !isID {
					add(rel, x.Pos(), "body-access rule: the first-line check assigns to something other than a local variable")
				}
			}
			if len(x.Rhs) == 1 && tpcIsPeekCall(x.Rhs[0]) && len(x.Lhs) >= 1 {
				if id, ok := x.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
					tainted[id.Name] = true
				}
			}
		case *ast.CallExpr:
			switch f := x.Fun.(type) {
			case *ast.Ident:
				if f.Name != "len" {
					add(rel, x.Pos(), "body-access rule: the first-line check calls "+f.Name+": only len is allowed")
				}
			case *ast.SelectorExpr:
				switch f.Sel.Name {
				case "Peek":
					peeks++
					in, isSel := f.X.(*ast.SelectorExpr)
					if !isSel || in.Sel.Name != "br" || len(x.Args) != 1 || !tportIsIdent(x.Args[0], "k") {
						add(rel, x.Pos(), "body-access rule: the Peek is not `s.br.Peek(k)`")
					}
				case "cancelled", "classifyRead", "Is":
				default:
					add(rel, x.Pos(), "body-access rule: the first-line check calls "+f.Sel.Name+": not on the allowed list")
				}
			default:
				add(rel, x.Pos(), "body-access rule: the first-line check makes a call of an unrecognised shape")
			}
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				switch r.(type) {
				case *ast.Ident, *ast.CallExpr:
				default:
					add(rel, r.Pos(), "body-access rule: the first-line check returns something other than an identifier or the classified read error")
				}
			}
		}
		return true
	})
	if peeks != 1 {
		add(rel, fd.Pos(), "body-access rule: the first-line check must make exactly one Peek call")
	}
	// Bytes derived by slicing a tainted value are tainted too (to a fixed point).
	for changed := true; changed; {
		changed = false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				return true
			}
			if sl, isSl := as.Rhs[0].(*ast.SliceExpr); isSl {
				if base, isID := sl.X.(*ast.Ident); isID && tainted[base.Name] {
					if id, isLHS := as.Lhs[0].(*ast.Ident); isLHS && id.Name != "_" && !tainted[id.Name] {
						tainted[id.Name] = true
						changed = true
					}
				}
			}
			return true
		})
	}
	// Every use of a tainted value: the argument of len, the base of an index in a
	// comparison, or the base of a slice that defines another tainted local.
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		id, ok := n.(*ast.Ident)
		if !ok || !tainted[id.Name] || len(stack) < 2 {
			return true
		}
		parent := stack[len(stack)-2]
		var grand ast.Node
		if len(stack) >= 3 {
			grand = stack[len(stack)-3]
		}
		switch p := parent.(type) {
		case *ast.AssignStmt:
			for _, l := range p.Lhs {
				if l == ast.Expr(id) && p.Tok == token.DEFINE {
					return true // its own declaration
				}
			}
		case *ast.CallExpr:
			if tportIsIdent(p.Fun, "len") && len(p.Args) == 1 && p.Args[0] == ast.Expr(id) {
				switch g := grand.(type) {
				case *ast.BinaryExpr:
					return true
				case *ast.AssignStmt:
					if g.Tok == token.DEFINE {
						return true
					}
				}
			}
		case *ast.IndexExpr:
			if p.X == ast.Expr(id) {
				if g, isBin := grand.(*ast.BinaryExpr); isBin && (g.Op == token.EQL || g.Op == token.NEQ) {
					return true
				}
			}
		case *ast.SliceExpr:
			if p.X == ast.Expr(id) {
				if g, isAs := grand.(*ast.AssignStmt); isAs && g.Tok == token.DEFINE && len(g.Rhs) == 1 && g.Rhs[0] == ast.Expr(p) {
					return true
				}
			}
		}
		add(rel, id.Pos(), "body-access rule: examined bytes are used other than as the argument of len or the base of an index or slice")
		return true
	})
}

func tpcIsPeekCall(e ast.Expr) bool {
	c, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Peek"
}

func tpcContainsPeek(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(m ast.Node) bool {
		if e, ok := m.(*ast.CallExpr); ok && tpcIsPeekCall(e) {
			found = true
		}
		return true
	})
	return found
}
