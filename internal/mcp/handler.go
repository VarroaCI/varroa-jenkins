package mcp

import (
	"context"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/varroaci/varroa-jenkins/internal/agent/guide"
	"github.com/varroaci/varroa-jenkins/internal/agent/skill"
	"github.com/varroaci/varroa-jenkins/internal/api"
)

// NewServer builds the MCP server that exposes Varroa's full CRUD surface as
// MCP tools. The HTTP endpoint and the in-process tool host both serve it.
func NewServer(deps *api.Dependencies) *server.MCPServer {
	// The scope gate leaves the write tools out of the tool list of a
	// read-only OAuth caller.
	hooks := &server.Hooks{}
	hooks.AddAfterListTools(dropWriteTools)
	// The task gate leaves out each tool that an agent task run may not call.
	hooks.AddAfterListTools(dropTaskTools(deps))
	mcpServer := server.NewMCPServer("varroa", "0.0.0-dev",
		server.WithToolCapabilities(false),
		// Validation checks each call against the tool schema before the
		// handler runs. The strict default sets additionalProperties to false
		// on each schema, so a call with an undeclared argument fails and
		// changes nothing.
		server.WithInputSchemaValidation(),
		server.WithStrictInputSchemaDefault(),
		server.WithInstructions(guide.Text),
		server.WithHooks(hooks),
	)
	// The scope gate checks the tool of each call on both protocols.
	mcpServer.Use(scopeMiddleware(mcpServer))
	mcpServer.Use(taskMiddleware(mcpServer, deps))

	registerAllTools(mcpServer, deps)
	registerMarkdownResource(mcpServer, guide.URI, "Varroa operator guide",
		"How Varroa works and how to investigate a problem with the Varroa tools.", guide.Text)
	registerMarkdownResource(mcpServer, skill.URI, skill.Name, skill.Description(), skill.Text)
	registerUIResources(mcpServer)
	return mcpServer
}

// registerMarkdownResource serves one fixed text as a resource. The text is
// public, so the resource needs no authorization check.
func registerMarkdownResource(s *server.MCPServer, uri, name, description, text string) {
	resource := mcp.NewResource(uri, name,
		mcp.WithResourceDescription(description),
		mcp.WithMIMEType("text/markdown"),
	)
	s.AddResource(resource, func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return []mcp.ResourceContents{mcp.TextResourceContents{
			URI:      uri,
			MIMEType: "text/markdown",
			Text:     text,
		}}, nil
	})
}

// HTTPHandler serves a server from NewServer on the MCP Streamable HTTP
// endpoint.
func HTTPHandler(s *server.MCPServer) http.Handler {
	return server.NewStreamableHTTPServer(s,
		server.WithStateLess(true),
	)
}

// NewHandler creates an HTTP handler that serves the MCP (Model Context Protocol)
// Streamable HTTP endpoint. It exposes Varroa's full CRUD surface as MCP tools.
func NewHandler(deps *api.Dependencies) http.Handler {
	return HTTPHandler(NewServer(deps))
}
