package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// outboundAPIs are the standard library calls and types that open a
// connection or look up a name. The dial hook of the outbound test
// catches the ones that go through the resolver or http.DefaultTransport;
// this catches a direct net.Dial or a client of its own in the source.
var outboundAPIs = map[string][]string{
	"net":               {"Dial", "DialTimeout", "DialTCP", "DialUDP", "DialIP", "DialUnix", "Dialer", "Resolver", "DefaultResolver", "LookupHost", "LookupIP", "LookupAddr", "LookupCNAME", "LookupMX", "LookupNS", "LookupTXT", "LookupSRV", "LookupPort"},
	"net/http":          {"Get", "Head", "Post", "PostForm", "DefaultClient", "DefaultTransport", "Client", "Transport", "NewRequest", "NewRequestWithContext"},
	"crypto/tls":        {"Dial", "DialWithDialer", "Dialer"},
	"net/smtp":          {"Dial", "SendMail"},
	"net/rpc":           {"Dial", "DialHTTP", "DialHTTPPath"},
	"log/syslog":        {"Dial", "New"},
	"net/http/httputil": {"NewSingleHostReverseProxy", "ReverseProxy"},
}

// allowedOutbound: the healthcheck command asks the server's own /healthz
// on loopback (distroless has no curl); it is a separate process, not the
// server.
var allowedOutbound = map[string]bool{
	"cmd/syncer-server/main.go healthcheck http.Client": true,
}

func TestSourceOpensNoOutboundConnection(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			found = append(found, outboundUses(t, path, filepath.ToSlash(rel))...)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range found {
		t.Errorf("%s: the server must not open connections", f)
	}
}

func outboundUses(t *testing.T, path, rel string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string][]string{} // local import name -> denied identifiers
	for _, imp := range file.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		deny, ok := outboundAPIs[p]
		if !ok {
			continue
		}
		name := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		names[name] = deny
	}
	var out []string
	for _, decl := range file.Decls {
		fn := ""
		if f, ok := decl.(*ast.FuncDecl); ok {
			fn = f.Name.Name
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			for _, d := range names[pkg.Name] {
				use := pkg.Name + "." + d
				if sel.Sel.Name == d && !allowedOutbound[rel+" "+fn+" "+use] {
					out = append(out, fset.Position(sel.Pos()).String()+" uses "+use)
				}
			}
			return true
		})
	}
	return out
}
