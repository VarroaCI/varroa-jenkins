package secrets

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// revealCallers lists each function that asks for the bytes of a Value or the
// text of a Token. A new line needs the reason why the caller cannot leak it.
var revealCallers = []string{
	// The identity goes only to the engine, in the body of the login.
	"internal/secrets/openbao/openbao.go Login Raw",
	// The token of the engine goes only to the engine, in a header.
	"internal/secrets/openbao/openbao.go Read Reveal",
	"internal/secrets/openbao/openbao.go Close Reveal",
	// The token goes into the reply of one bus request, and nowhere else.
	"internal/secrets/identity/reply.go EncodeReply Raw",
	// The test for a reply with no token.
	"internal/secrets/identityrelay/relay.go Token Raw",
	// The token goes into one stream message to the mite that asked for it.
	"internal/mite/identity_bridge.go replyIdentity Raw",
	// The value goes into the answer of the loopback route, for the plugin that
	// asked for it.
	"cmd/mite/secrets.go readSecrets Reveal",
	// The value goes into a forge.Token, which prints [redacted], or it is the
	// user name or the App ID of the credential.
	"internal/controller/forgeops/engine.go credentialOf Reveal",
	// The value goes into a provider.Key, which prints [redacted] and gives its bytes
	// only to the header of a model call.
	"internal/assistantconfig/enginekeys.go read Reveal",
	// The value goes into the answer of the token endpoint, for the egress gateway
	// that asked for it.
	"internal/controller/agenttasks/tokenendpoint/engine.go headerValue Reveal",
	// The engine in memory is for tests.
	"internal/secrets/secretstest/conformance.go sign Raw",
	"internal/secrets/secretstest/conformance.go wantValue Reveal",
	"internal/secrets/secretstest/memory.go refusedClaim Raw",
	// The test looks for this token in the logs, the events, and the rows.
	"internal/assistantconfig/enginekeytest/enginekeytest.go startBus Raw",
}

// otherReveals lists the calls of the method Reveal of forge.Token, which is
// another type. The test reads names and no types, because a file can call the
// method of a Value with no import of this package.
var otherReveals = []string{
	"internal/controller/forgeops/bundle.go gitAuth Reveal",
	"internal/controller/forgeops/readonly.go ReadOnlyToken Reveal",
	// The key signs the App token, and the parser error stays inside.
	"internal/forge/githubapp.go appToken Reveal",
	"internal/forge/http.go do Reveal",
}

// TestRevealCallers compares the callers in the sources with the two lists.
func TestRevealCallers(t *testing.T) {
	var got []string
	for _, tree := range []string{"api", "bundles", "cmd", "hack", "internal", "pkg", "plugin"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, tree), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			calls, err := revealsIn(path)
			for _, c := range calls {
				got = append(got, filepath.ToSlash(rel)+" "+c)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(got)
	got = slices.Compact(got)
	want := slices.Concat(revealCallers, otherReveals)
	for _, g := range got {
		if !slices.Contains(want, g) {
			t.Errorf("a new caller needs a line in revealCallers, or in otherReveals for another type: %s", g)
		}
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("a list holds a caller that does not exist: %s", w)
		}
	}
}

// revealsIn returns "<function> <method>" for each use in a file. A method value
// with no call also counts for Reveal. Raw is a common field name, so only its
// call counts.
func revealsIn(path string) ([]string, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, decl := range file.Decls {
		name := "(package)"
		if f, ok := decl.(*ast.FuncDecl); ok {
			name = f.Name.Name
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if n.Sel.Name == "Reveal" {
					out = append(out, name+" Reveal")
				}
			case *ast.CallExpr:
				if s, ok := n.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Raw" && len(n.Args) == 0 {
					out = append(out, name+" Raw")
				}
			}
			return true
		})
	}
	return out, nil
}
