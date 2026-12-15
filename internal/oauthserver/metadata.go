package oauthserver

import (
	"encoding/json"
	"net/http"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

// The two metadata documents. Both sit outside /api/, so the authentication
// middleware passes them.
const (
	pathResourceMetadata    = "/.well-known/oauth-protected-resource"
	pathResourceMetadataMCP = "/.well-known/oauth-protected-resource/api/v1/mcp"
	pathServerMetadata      = "/.well-known/oauth-authorization-server"
)

// serverMetadata is the authorization server metadata document. The field
// order is the order of the document. registration_endpoint is present only
// while a registrar exists, and client_id_metadata_document_supported only
// while a metadata document fetcher exists.
type serverMetadata struct {
	Issuer                                 string   `json:"issuer"`
	AuthorizationEndpoint                  string   `json:"authorization_endpoint"`
	TokenEndpoint                          string   `json:"token_endpoint"`
	RegistrationEndpoint                   string   `json:"registration_endpoint,omitempty"`
	RevocationEndpoint                     string   `json:"revocation_endpoint"`
	ResponseTypesSupported                 []string `json:"response_types_supported"`
	ResponseModesSupported                 []string `json:"response_modes_supported"`
	GrantTypesSupported                    []string `json:"grant_types_supported"`
	TokenEndpointAuthMethodsSupported      []string `json:"token_endpoint_auth_methods_supported"`
	RevocationEndpointAuthMethodsSupported []string `json:"revocation_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported          []string `json:"code_challenge_methods_supported"`
	ScopesSupported                        []string `json:"scopes_supported"`
	IssParameterSupported                  bool     `json:"authorization_response_iss_parameter_supported"`
	ClientIDMetadataDocumentSupported      bool     `json:"client_id_metadata_document_supported,omitempty"`
}

// RegisterMetadata mounts the Protected Resource Metadata of the MCP endpoint
// and the authorization server metadata on mux. The BFF calls it only when
// OAuth is effective; with OAuth off each document answers 404.
func (s *Server) RegisterMetadata(mux *http.ServeMux) {
	resource := mcpserver.NewProtectedResourceMetadataHandler(mcpserver.ProtectedResourceMetadataConfig{
		Resource:               s.canonical,
		AuthorizationServers:   []string{s.issuer},
		ScopesSupported:        []string{"mcp:read", "mcp:write"},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Varroa",
	})
	mux.Handle(pathResourceMetadataMCP, resource)
	mux.Handle(pathResourceMetadata, resource)
	mux.Handle(pathServerMetadata, s.serverMetadataHandler())
}

// serverMetadataHandler answers the methods as the handler of the protected
// resource document does: GET and HEAD give the document, OPTIONS gives 204,
// and each other method gives 405.
func (s *Server) serverMetadataHandler() http.Handler {
	doc := serverMetadata{
		Issuer:                                 s.issuer,
		AuthorizationEndpoint:                  s.issuer + pathAuthorize,
		TokenEndpoint:                          s.issuer + pathToken,
		RevocationEndpoint:                     s.issuer + pathRevoke,
		ResponseTypesSupported:                 []string{"code"},
		ResponseModesSupported:                 []string{"query"},
		GrantTypesSupported:                    []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:      []string{"none"},
		RevocationEndpointAuthMethodsSupported: []string{"none"},
		CodeChallengeMethodsSupported:          []string{"S256"},
		ScopesSupported:                        []string{"mcp:read", "mcp:write", "offline_access"},
		IssParameterSupported:                  true,
		ClientIDMetadataDocumentSupported:      s.lookup.fetcher != nil,
	}
	if s.registrar != nil {
		doc.RegistrationEndpoint = s.issuer + pathRegister
	}
	body, err := json.Marshal(doc)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodGet, http.MethodHead:
		default:
			h.Set("Allow", "GET, HEAD, OPTIONS")
			writeJSON(w, http.StatusMethodNotAllowed, `{"error":"method not allowed"}`, true)
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, `{"error":"server_error"}`, true)
			return
		}
		h.Set("Content-Type", "application/json")
		h.Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	})
}
