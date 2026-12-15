package gates

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"
)

// The transport caps gate: the transport's caps and timers stay at their pinned
// values. The one other number the transport carries, the 64-byte examination
// window of the first-line check, is pinned by the protocol gate; nothing here
// is raised:
//
//	constants: the three caps and the four timers, and the bound of an error body,
//	       are each declared once in config.go's default block with the pinned
//	       value: line 1 MiB, event 4 MiB, stream 256 MiB, connect 10 s, first
//	       event 120 s, idle 300 s, total 30 min, error body 64 KiB;
//	withDefaults: withDefaults assigns each Config field its own default constant
//	       and nothing else, so a default cannot be scaled or replaced at the point
//	       of use;
//	Config fields: the Config struct has exactly the pinned fields, in order: there
//	       is no field that could switch the candidate-stream check or any limit off
//	       or on;
//	environment: no non-test source of the package reads the environment
//	       (os.Getenv, os.LookupEnv, os.Environ, os.ExpandEnv): no environment
//	       variable can change behaviour.
//
// Syntactic: a number can still be raised through a type conversion the evaluator
// reads as written; the evaluator accepts only integer literals, shifts, products
// and the time units, and anything else is a hit, not a pass.
const (
	// transportCapsDir is the transport package's directory.
	transportCapsDir  = "internal/upstream/chatgpt/transport/"
	transportCapsFile = transportCapsDir + "config.go"
)

// transportCapsPinned are the pinned constants and their values (nanoseconds or bytes).
var transportCapsPinned = []struct {
	name string
	val  int64
}{
	{"defaultConnectTimeout", 10 * 1e9},
	{"defaultFirstEventTimeout", 120 * 1e9},
	{"defaultIdleTimeout", 300 * 1e9},
	{"defaultTotalTimeout", 30 * 60 * 1e9},
	{"defaultMaxLineBytes", 1 << 20},
	{"defaultMaxEventBytes", 4 << 20},
	{"defaultMaxStreamBytes", 256 << 20},
	{"errorBodyLimit", 64 << 10},
}

// transportCapsFieldDefaults maps each defaulted Config field to its default constant.
var transportCapsFieldDefaults = [][2]string{
	{"ConnectTimeout", "defaultConnectTimeout"}, {"FirstEventTimeout", "defaultFirstEventTimeout"},
	{"IdleTimeout", "defaultIdleTimeout"}, {"TotalTimeout", "defaultTotalTimeout"},
	{"MaxLineBytes", "defaultMaxLineBytes"}, {"MaxEventBytes", "defaultMaxEventBytes"},
	{"MaxStreamBytes", "defaultMaxStreamBytes"},
}

// transportCapsConfigFields are the fields of Config, in order, with their types.
var transportCapsConfigFields = [][2]string{
	{"Store", "*codexstore.Store"}, {"Version", "string"}, {"Clock", "stream.Clock"},
	{"ConnectTimeout", "time.Duration"}, {"FirstEventTimeout", "time.Duration"}, {"IdleTimeout", "time.Duration"}, {"TotalTimeout", "time.Duration"},
	{"MaxLineBytes", "int"}, {"MaxEventBytes", "int"}, {"MaxStreamBytes", "int64"},
	{"TestRoundTripper", "http.RoundTripper"},
}

// transportCapsUnits are the time units the evaluator knows.
var transportCapsUnits = map[string]int64{"Nanosecond": 1, "Microsecond": 1e3, "Millisecond": 1e6, "Second": 1e9, "Minute": 60 * 1e9, "Hour": 3600 * 1e9}

// transportCapsEval evaluates an integer constant expression of the few shapes the
// defaults use: a literal, a product, a left shift, a time unit, parentheses.
func transportCapsEval(e ast.Expr) (int64, bool) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return transportCapsEval(x.X)
	case *ast.BasicLit:
		if x.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseInt(strings.ReplaceAll(x.Value, "_", ""), 0, 64)
		return v, err == nil
	case *ast.SelectorExpr:
		if tportIsIdent(x.X, "time") {
			v, ok := transportCapsUnits[x.Sel.Name]
			return v, ok
		}
	case *ast.BinaryExpr:
		l, lok := transportCapsEval(x.X)
		r, rok := transportCapsEval(x.Y)
		if !lok || !rok {
			return 0, false
		}
		switch x.Op {
		case token.MUL:
			return l * r, true
		case token.SHL:
			if r < 0 || r > 40 {
				return 0, false
			}
			return l << uint(r), true
		}
	}
	return 0, false
}

// RunTransportCapsGate is the transport caps gate over the non-test Go files of
// the transport package. Fail-closed: a missing constant, Config or withDefaults
// is a hit.
func RunTransportCapsGate(root string) ([]Hit, error) {
	fset, parsed, err := tportParse(root, func(rel string) bool { return strings.HasPrefix(rel, transportCapsDir) })
	if err != nil {
		return nil, err
	}
	var hits []Hit
	add := func(rel string, pos token.Pos, what string) {
		line := 0
		if pos.IsValid() {
			line = fset.Position(pos).Line
		}
		hits = append(hits, Hit{File: rel, N: line, Text: "transport caps: " + what})
	}
	declared := map[string]int{}
	values := map[string]int64{}
	var defaults *ast.FuncDecl
	var defaultsRel string
	defaultsN, cfgN := 0, 0
	for _, pf := range parsed {
		for _, d := range pf.f.Decls {
			switch x := d.(type) {
			case *ast.GenDecl:
				for _, sp := range x.Specs {
					switch s := sp.(type) {
					case *ast.ValueSpec:
						if x.Tok != token.CONST {
							continue
						}
						for i, nm := range s.Names {
							for _, p := range transportCapsPinned {
								if nm.Name != p.name {
									continue
								}
								declared[p.name]++
								if i >= len(s.Values) {
									add(pf.rel, nm.Pos(), "constants: "+p.name+" has no value")
									continue
								}
								v, ok := transportCapsEval(s.Values[i])
								if !ok {
									add(pf.rel, nm.Pos(), "constants: "+p.name+" is not a plain product, shift or literal")
									continue
								}
								values[p.name] = v
							}
						}
					case *ast.TypeSpec:
						if s.Name.Name == "Config" {
							cfgN++
							transportCapsCheckConfig(s, pf.rel, add)
						}
					}
				}
			case *ast.FuncDecl:
				if x.Recv != nil && x.Name.Name == "withDefaults" {
					defaultsN++
					defaults, defaultsRel = x, pf.rel
				}
			}
		}
		// The environment.
		ast.Inspect(pf.f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, isSel := c.Fun.(*ast.SelectorExpr); isSel && tportIsIdent(sel.X, "os") {
					switch sel.Sel.Name {
					case "Getenv", "LookupEnv", "Environ", "ExpandEnv", "Expand":
						add(pf.rel, c.Pos(), "environment: the transport reads the environment through os."+sel.Sel.Name)
					}
				}
			}
			return true
		})
	}
	for _, p := range transportCapsPinned {
		switch {
		case declared[p.name] != 1:
			add(transportCapsFile, token.NoPos, "constants: "+p.name+" must be declared exactly once")
		case values[p.name] != p.val:
			add(transportCapsFile, token.NoPos, "constants: "+p.name+" is not its pinned value")
		}
	}
	if cfgN != 1 {
		add(transportCapsFile, token.NoPos, "Config fields: the Config type must be declared exactly once")
	}
	if defaultsN != 1 {
		add(transportCapsFile, token.NoPos, "withDefaults: withDefaults must be declared exactly once")
	} else {
		transportCapsCheckDefaults(defaults, defaultsRel, add)
	}
	if len(parsed) == 0 {
		add(transportCapsDir, token.NoPos, "no non-test source was scanned")
	}
	return hits, nil
}

// transportCapsCheckConfig holds the Config struct to the pinned fields.
func transportCapsCheckConfig(ts *ast.TypeSpec, rel string, add func(string, token.Pos, string)) {
	st, ok := ts.Type.(*ast.StructType)
	if !ok {
		add(rel, ts.Pos(), "Config fields: Config is not a struct")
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
	same := len(got) == len(transportCapsConfigFields)
	for i := 0; same && i < len(got); i++ {
		same = got[i] == transportCapsConfigFields[i]
	}
	if !same {
		add(rel, st.Pos(), "Config fields: the Config fields are not exactly the pinned list (no switch, no new limit)")
	}
}

// transportCapsCheckDefaults: every defaulted field is assigned its own constant,
// once, and no other Config limit field is assigned in withDefaults.
func transportCapsCheckDefaults(fd *ast.FuncDecl, rel string, add func(string, token.Pos, string)) {
	assigned := map[string]string{}
	count := map[string]int{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		sel, ok := as.Lhs[0].(*ast.SelectorExpr)
		if !ok || !tportIsIdent(sel.X, "cfg") {
			return true
		}
		count[sel.Sel.Name]++
		if id, isID := as.Rhs[0].(*ast.Ident); isID {
			assigned[sel.Sel.Name] = id.Name
		} else {
			assigned[sel.Sel.Name] = "?"
		}
		return true
	})
	for _, p := range transportCapsFieldDefaults {
		if count[p[0]] != 1 || assigned[p[0]] != p[1] {
			add(rel, fd.Pos(), "withDefaults: withDefaults does not assign "+p[0]+" exactly once from "+p[1])
		}
	}
}
