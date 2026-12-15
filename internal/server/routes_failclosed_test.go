package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strconv"
	"testing"

	"github.com/prompted-labs/prompted-gateway/internal/auth"
)

// TestBatchRouteAccessDefaultsRefuse pins the fail-closed defaults of the two
// functions that carry the creating request's route access decision with a
// batch. A context with no decision is captured as a
// refusal, and a stored value that is not a RouteAccess restores as a refusal,
// so a batch item is never more privileged than the request that made it.
func TestBatchRouteAccessDefaultsRefuse(t *testing.T) {
	refused := auth.RouteAccess{Reason: auth.ForbidPeerNotLoopback}
	allowed := auth.RouteAccess{Allowed: true}

	t.Run("capture of an empty context is a refusal", func(t *testing.T) {
		got, ok := captureRouteAccess(context.Background()).(auth.RouteAccess)
		if !ok {
			t.Fatalf("captured value is not a RouteAccess: %T", captureRouteAccess(context.Background()))
		}
		if got.Allowed || got != refused {
			t.Fatalf("captured %+v, want the refusal %+v", got, refused)
		}
	})

	t.Run("capture keeps a stored decision as it is", func(t *testing.T) {
		for _, want := range []auth.RouteAccess{allowed, refused} {
			ctx := auth.WithRouteAccess(context.Background(), want)
			if got := captureRouteAccess(ctx); got != any(want) {
				t.Errorf("captured %+v, want %+v", got, want)
			}
		}
	})

	t.Run("restore of a missing or foreign value is a refusal", func(t *testing.T) {
		for name, captured := range map[string]any{
			"nil":        nil,
			"wrong type": "allowed",
			"pointer":    &allowed,
			"bool true":  true,
		} {
			ctx := restoreRouteAccess(context.Background(), captured)
			got, ok := auth.RouteAccessFromContext(ctx)
			if !ok {
				t.Errorf("%s: the restored context carries no decision", name)
				continue
			}
			if got.Allowed || got != refused {
				t.Errorf("%s: restored %+v, want the refusal %+v", name, got, refused)
			}
		}
	})

	t.Run("restore of a stored decision puts it on the item context", func(t *testing.T) {
		for _, want := range []auth.RouteAccess{allowed, refused} {
			got, ok := auth.RouteAccessFromContext(restoreRouteAccess(context.Background(), want))
			if !ok || got != want {
				t.Errorf("restored %+v (ok=%v), want %+v", got, ok, want)
			}
		}
	})

	t.Run("a batch made outside the create route stays refused end to end", func(t *testing.T) {
		captured := captureRouteAccess(context.Background())
		got, ok := auth.RouteAccessFromContext(restoreRouteAccess(context.Background(), captured))
		if !ok || got.Allowed {
			t.Fatalf("item context after capture and restore: %+v (ok=%v), want a refusal", got, ok)
		}
	})
}

// TestHandlerRegistersExactlyTheSixRoutePatterns pins the route table of
// Server.Handler: the four Anthropic-surface patterns, then the two
// batch mount patterns that forward to the batches sub-mux. The sub-mux's own
// five patterns are the batches package's and are not listed here. The patterns
// are read from the source of Handler, so an added or removed registration
// turns this red even when no other test exercises the route.
func TestHandlerRegistersExactlyTheSixRoutePatterns(t *testing.T) {
	want := []string{
		"GET /healthz",
		"POST /v1/messages",
		"POST /v1/messages/count_tokens",
		"GET /v1/models",
		"/v1/messages/batches",
		"/v1/messages/batches/",
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	found := false
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Handler" || fn.Recv == nil {
			continue
		}
		found = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Handle" && sel.Sel.Name != "HandleFunc" || len(call.Args) == 0 {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				t.Errorf("a registration whose pattern is not a string literal at %s", fset.Position(call.Pos()))
				return true
			}
			p, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, p)
			return true
		})
	}
	if !found {
		t.Fatal("the Handler method was not found in server.go")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("registered patterns\n got  %q\n want %q", got, want)
	}
}
