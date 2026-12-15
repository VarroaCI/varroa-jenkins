package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

const scopeTestRMU = "https://dash.example/.well-known/oauth-protected-resource/api/v1/mcp"

var (
	readGrant  = auth.Credential{Kind: auth.CredentialOAuth, ClientID: "c", ClientName: "Client", GrantID: "g", Scopes: []string{"mcp:read"}}
	writeGrant = auth.Credential{Kind: auth.CredentialOAuth, ClientID: "c", ClientName: "Client", GrantID: "g", Scopes: []string{"mcp:read", "mcp:write"}}
)

// scopeEndpoint serves /api/v1/mcp as the BFF mounts it, behind a stub of
// the authentication middleware that sets the admin claims and cred. A nil
// cred sets no credential.
func scopeEndpoint(t *testing.T, cred *auth.Credential) *httptest.Server {
	t.Helper()
	s := NewServer(adminDeps())
	h := ScopeGate(s, scopeTestRMU, HTTPHandler(s))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := auth.ContextWithClaims(r.Context(), mcpAdminClaims)
		if cred != nil {
			ctx = auth.ContextWithCredential(ctx, *cred)
		}
		h.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// scopeClient starts an MCP client on srv. handshake selects the protocol
// before 2026-07-28.
func scopeClient(t *testing.T, srv *httptest.Server, handshake bool) *client.Client {
	t.Helper()
	ctx := context.Background()
	tr, err := transport.NewStreamableHTTP(srv.URL)
	if err != nil {
		t.Fatalf("transport: %v", err)
	}
	var opts []client.ClientOption
	if handshake {
		opts = append(opts, client.WithProtocolVersion(mcpgo.ProtocolVersion20251125))
	}
	c := client.NewClient(tr, opts...)
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Initialize(ctx, mcpgo.InitializeRequest{Params: mcpgo.InitializeParams{
		ProtocolVersion: mcpgo.LATEST_PROTOCOL_VERSION,
		ClientInfo:      mcpgo.Implementation{Name: "scope-test", Version: "1"},
	}}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return c
}

// scopeListed lists the tools of c, by name.
func scopeListed(t *testing.T, c *client.Client) []string {
	t.Helper()
	list, err := c.ListTools(context.Background(), mcpgo.ListToolsRequest{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, 0, len(list.Tools))
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

// toolsOfKind gives the names of expectedToolKinds with a read kind (read
// true) or with any other kind (read false).
func toolsOfKind(read bool) []string {
	var out []string
	for name, k := range expectedToolKinds {
		if (k == kindRead) == read {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func resultText(res *mcpgo.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if txt, ok := c.(mcpgo.TextContent); ok {
			sb.WriteString(txt.Text)
		}
	}
	return sb.String()
}

// modernCall posts a 2026-07-28 tools/call of name to srv. nameHeader is the
// Mcp-Name value.
func modernCall(t *testing.T, srv *httptest.Server, name, nameHeader string, args map[string]any) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": name, "arguments": args,
			"_meta": map[string]any{
				mcpgo.MetaKeyProtocolVersion:    mcpgo.ProtocolVersion20260728,
				mcpgo.MetaKeyClientInfo:         map[string]any{"name": "scope-test", "version": "1"},
				mcpgo.MetaKeyClientCapabilities: map[string]any{},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcpgo.HeaderProtocolVersion, mcpgo.ProtocolVersion20260728)
	req.Header.Set(mcpgo.HeaderMethod, string(mcpgo.MethodToolsCall))
	req.Header.Set(mcpgo.HeaderName, nameHeader)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	var b bytes.Buffer
	if _, err := b.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return b.String()
}

func b64Name(name string) string {
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
}

// TestScopeGate checks the scope gate of a read-only OAuth grant (R41, D15).
func TestScopeGate(t *testing.T) {
	ctx := context.Background()
	const forbidden = `Bearer error="insufficient_scope", scope="mcp:write", resource_metadata="` + scopeTestRMU + `", error_description="This grant holds mcp:read."`

	for _, handshake := range []bool{false, true} {
		era := "stateless"
		if handshake {
			era = "handshake"
		}
		t.Run(era+"/the tool list holds no write tool and no proxy tool", func(t *testing.T) {
			c := scopeClient(t, scopeEndpoint(t, &readGrant), handshake)
			got := scopeListed(t, c)
			if want := toolsOfKind(true); !slices.Equal(got, want) {
				t.Fatalf("listed %v, want the read tools %v", got, want)
			}
			if slices.Contains(got, "call_jenkins_tool") {
				t.Fatal("the list holds call_jenkins_tool")
			}
		})
	}

	t.Run("2026-07-28 write call answers 403", func(t *testing.T) {
		srv := scopeEndpoint(t, &readGrant)
		for _, tc := range []struct{ tool, header string }{
			{"delete_group", b64Name("delete_group")},
			{"delete_group", "delete_group"},
			{"call_jenkins_tool", b64Name("call_jenkins_tool")},
		} {
			resp := modernCall(t, srv, tc.tool, tc.header, map[string]any{"name": "admins"})
			if body := readBody(t, resp); resp.StatusCode != http.StatusForbidden || body != `{"error":"insufficient scope"}` {
				t.Fatalf("%s (%s): %d %s, want 403 with the insufficient scope body", tc.tool, tc.header, resp.StatusCode, body)
			}
			if got := resp.Header.Values("WWW-Authenticate"); len(got) != 1 || got[0] != forbidden {
				t.Fatalf("WWW-Authenticate %q, want %q", got, forbidden)
			}
			if resp.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("Content-Type %q", resp.Header.Get("Content-Type"))
			}
		}
	})

	t.Run("2026-07-28 read call passes", func(t *testing.T) {
		resp := modernCall(t, scopeEndpoint(t, &readGrant), "get_me", b64Name("get_me"), map[string]any{})
		if body := readBody(t, resp); resp.StatusCode != http.StatusOK || resp.Header.Get("WWW-Authenticate") != "" || !strings.Contains(body, "admin-user") {
			t.Fatalf("get_me: %d, WWW-Authenticate %q, body %s", resp.StatusCode, resp.Header.Get("WWW-Authenticate"), body)
		}
	})

	t.Run("handshake write call gets the tool error", func(t *testing.T) {
		c := scopeClient(t, scopeEndpoint(t, &readGrant), true)
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"delete_group", map[string]any{"name": "admins"}},
			{"call_jenkins_tool", map[string]any{"namespace": "ns", "name": "ctrl", "method": "tools/list"}},
		} {
			res, err := c.CallTool(ctx, mcpgo.CallToolRequest{Params: mcpgo.CallToolParams{Name: tc.tool, Arguments: tc.args}})
			if err != nil {
				t.Fatalf("%s: %v", tc.tool, err)
			}
			if !res.IsError || resultText(res) != insufficientScope {
				t.Fatalf("%s: error %v text %q, want %q", tc.tool, res.IsError, resultText(res), insufficientScope)
			}
		}
	})

	t.Run("the tool middleware refuses a write call with no header check", func(t *testing.T) {
		// The header check runs before mcp-go only on the HTTP endpoint. The
		// in-process path has no header check, so the middleware decides.
		s := NewServer(adminDeps())
		cctx := auth.ContextWithCredential(auth.ContextWithClaims(ctx, mcpAdminClaims), readGrant)
		msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_group","arguments":{"name":"admins"}}}`
		raw, err := json.Marshal(s.HandleMessage(cctx, json.RawMessage(msg)))
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(raw), insufficientScope) {
			t.Fatalf("answer %s, want the tool error", raw)
		}
	})

	t.Run("a write scope passes", func(t *testing.T) {
		srv := scopeEndpoint(t, &writeGrant)
		if got, want := scopeListed(t, scopeClient(t, srv, false)), toolsOfKind(true); len(got) <= len(want) {
			t.Fatalf("listed %d tools, want more than the %d read tools", len(got), len(want))
		}
		resp := modernCall(t, srv, "delete_group", b64Name("delete_group"), map[string]any{"name": "admins"})
		if body := readBody(t, resp); resp.StatusCode != http.StatusOK || strings.Contains(body, insufficientScope) {
			t.Fatalf("a write grant: %d %s", resp.StatusCode, body)
		}
	})

	for _, cred := range []*auth.Credential{
		{Kind: auth.CredentialAPIKey, KeyPrefix: "abc"},
		{Kind: auth.CredentialTenantAgent},
		{Kind: auth.CredentialSession},
		nil,
	} {
		kind := "none"
		if cred != nil {
			kind = string(cred.Kind)
		}
		t.Run("other credential passes/"+kind, func(t *testing.T) {
			srv := scopeEndpoint(t, cred)
			got := scopeListed(t, scopeClient(t, srv, false))
			if !slices.Contains(got, "call_jenkins_tool") || !slices.Contains(got, "delete_group") {
				t.Fatalf("listed %v, want the write tools", got)
			}
			resp := modernCall(t, srv, "delete_group", b64Name("delete_group"), map[string]any{"name": "admins"})
			if body := readBody(t, resp); resp.StatusCode != http.StatusOK || strings.Contains(body, insufficientScope) {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
		})
	}

	t.Run("the gate passes each other request to mcp-go", func(t *testing.T) {
		s := NewServer(adminDeps())
		var reached int
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached++; w.WriteHeader(http.StatusOK) })
		gate := ScopeGate(s, scopeTestRMU, next)
		for _, tc := range []struct{ name, version, method, header string }{
			{"undecodable name", mcpgo.ProtocolVersion20260728, "tools/call", "=?base64?!!!?="},
			{"unknown tool", mcpgo.ProtocolVersion20260728, "tools/call", "no_such_tool"},
			{"read tool", mcpgo.ProtocolVersion20260728, "tools/call", "get_me"},
			{"tools/list", mcpgo.ProtocolVersion20260728, "tools/list", "delete_group"},
			{"handshake protocol", mcpgo.ProtocolVersion20251125, "tools/call", "delete_group"},
			{"no protocol header", "", "tools/call", "delete_group"},
		} {
			reached = 0
			r := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", nil)
			r = r.WithContext(auth.ContextWithCredential(r.Context(), readGrant))
			if tc.version != "" {
				r.Header.Set(mcpgo.HeaderProtocolVersion, tc.version)
			}
			r.Header.Set(mcpgo.HeaderMethod, tc.method)
			r.Header.Set(mcpgo.HeaderName, tc.header)
			rec := httptest.NewRecorder()
			gate.ServeHTTP(rec, r)
			if reached != 1 || rec.Code != http.StatusOK {
				t.Fatalf("%s: reached %d, code %d; want the next handler", tc.name, reached, rec.Code)
			}
		}
	})
}

// TestEveryToolHasReadClass checks that the scope gate classes each
// registered tool as its kind says: a kindRead tool is a read tool, and each
// other tool, the Jenkins proxy tool included, is a write tool. A tool with
// no entry in expectedToolKinds fails here and in TestEveryToolIsClassified.
func TestEveryToolHasReadClass(t *testing.T) {
	tools := NewServer(newTestDeps()).ListTools()
	if len(tools) == 0 {
		t.Fatal("no tool is registered")
	}
	for name, st := range tools {
		kind, ok := expectedToolKinds[name]
		if !ok {
			t.Errorf("%s has no kind in expectedToolKinds", name)
			continue
		}
		if st.Tool.Annotations.ReadOnlyHint == nil {
			t.Errorf("%s has no readOnlyHint", name)
		}
		if got, want := readTool(st.Tool), kind == kindRead; got != want {
			t.Errorf("%s: read class %v, want %v", name, got, want)
		}
	}
	if st := tools["call_jenkins_tool"]; st == nil || readTool(st.Tool) {
		t.Error("call_jenkins_tool is not a write tool")
	}
}

// taskToolNames answers the tools that tools/list holds and ListTools does
// not: in mcp-go v1.5.0 these are the tools of AddTaskTool.
func taskToolNames(ctx context.Context, s *server.MCPServer) ([]string, error) {
	regular := s.ListTools()
	var names []string
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": params})
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(s.HandleMessage(ctx, req))
		if err != nil {
			return nil, err
		}
		var body struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Result *mcpgo.ListToolsResult `json:"result"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, err
		}
		if body.Error != nil {
			return nil, fmt.Errorf("tools/list: error %d: %s", body.Error.Code, body.Error.Message)
		}
		if body.Result == nil {
			return nil, errors.New("tools/list: an answer with no result")
		}
		for _, tool := range body.Result.Tools {
			if _, ok := regular[tool.Name]; !ok {
				names = append(names, tool.Name)
			}
		}
		if body.Result.NextCursor == "" {
			return names, nil
		}
		cursor = string(body.Result.NextCursor)
	}
}

// TestNoTaskTools fails when a task tool is registered: mcp-go runs such a
// tool without the tool middleware, so the scope gate would not check it.
func TestNoTaskTools(t *testing.T) {
	ctx := context.Background()
	names, err := taskToolNames(ctx, NewServer(newTestDeps()))
	if err != nil {
		t.Fatalf("taskToolNames: %v", err)
	}
	if len(names) != 0 {
		t.Fatalf("task tools are registered: %v", names)
	}

	t.Run("a task tool is found", func(t *testing.T) {
		s := server.NewMCPServer("fixture", "0", server.WithToolCapabilities(false))
		s.AddTool(mcpgo.NewTool("plain"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("ok"), nil
		})
		s.AddTaskTool(mcpgo.NewTool("task"),
			func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CreateTaskResult, error) { return nil, nil })
		got, err := taskToolNames(ctx, s)
		if err != nil {
			t.Fatalf("taskToolNames: %v", err)
		}
		if !slices.Equal(got, []string{"task"}) {
			t.Fatalf("task tools %v, want [task]", got)
		}
	})
}
