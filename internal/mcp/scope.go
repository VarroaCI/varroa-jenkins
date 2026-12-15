package mcp

import (
	"context"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// insufficientScope is the tool error of a write tool call through a grant
// without mcp:write.
const insufficientScope = "insufficient scope: this grant holds mcp:read"

// readOnlyCaller reports whether the credential of ctx is an OAuth
// credential without mcp:write. Each other credential passes the scope gate.
func readOnlyCaller(ctx context.Context) bool {
	c, ok := auth.CredentialFrom(ctx)
	return ok && !c.MayWrite()
}

// readTool reports whether t is a read tool: its annotations carry
// readOnlyHint true. addTool sets that hint only for kindRead, so each other
// tool is a write tool, the Jenkins proxy tool included. A tool with no hint
// is a write tool.
func readTool(t mcp.Tool) bool {
	return t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint
}

// dropWriteTools is the tools/list hook of the scope gate. For a read-only
// caller it leaves only the read tools in the result. The result keeps a
// non-nil list, so an empty list goes out as [].
func dropWriteTools(ctx context.Context, _ any, _ *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
	if result == nil || !readOnlyCaller(ctx) {
		return
	}
	kept := make([]mcp.Tool, 0, len(result.Tools))
	for _, t := range result.Tools {
		if readTool(t) {
			kept = append(kept, t)
		}
	}
	result.Tools = kept
}

// scopeMiddleware is the call check of the scope gate on both protocols. It
// resolves the tool of the call on s and answers the tool error for a write
// tool of a read-only caller. A name that s does not hold is refused too.
// mcp-go runs a tool of AddTaskTool without this middleware, so no task tool
// may be registered.
func scopeMiddleware(s *server.MCPServer) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if readOnlyCaller(ctx) {
				if t := s.GetTool(req.Params.Name); t == nil || !readTool(t.Tool) {
					return mcp.NewToolResultError(insufficientScope), nil
				}
			}
			return next(ctx, req)
		}
	}
}

// ScopeGate refuses a write tool call of a read-only caller on the
// 2026-07-28 protocol before mcp-go runs it. It reads the tool name from the
// Mcp-Name header; mcp-go refuses a request whose header and body differ. A
// name that does not decode, or that s does not hold, goes on to mcp-go,
// which refuses it. The tool middleware stays the second check.
func ScopeGate(s *server.MCPServer, resourceMetadataURL string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if readOnlyCaller(r.Context()) &&
			mcp.IsModernProtocol(r.Header.Get(mcp.HeaderProtocolVersion)) &&
			r.Header.Get(mcp.HeaderMethod) == string(mcp.MethodToolsCall) {
			if name, ok := mcp.DecodeHeaderValue(r.Header.Get(mcp.HeaderName)); ok {
				if t := s.GetTool(name); t != nil && !readTool(t.Tool) {
					w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="mcp:write", resource_metadata="`+
						resourceMetadataURL+`", error_description="This grant holds mcp:read."`)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":"insufficient scope"}`))
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
