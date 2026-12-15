package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestMCPListenAddr checks the bind address of mcp serve. An empty host binds
// the loopback address, and a host that is not loopback is refused.
func TestMCPListenAddr(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		wantErr  bool
	}{
		{in: ":8811", want: "127.0.0.1:8811"},
		{in: "127.0.0.1:8811", want: "127.0.0.1:8811"},
		{in: "[::1]:8811", want: "[::1]:8811"},
		{in: "localhost:8811", want: "localhost:8811"},
		{in: "0.0.0.0:8811", wantErr: true},
		{in: "192.0.2.10:8811", wantErr: true},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := mcpListenAddr(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("mcpListenAddr(%q) = %q, want an error", tc.in, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("mcpListenAddr(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
			}
		})
	}
}

func TestMCPServe(t *testing.T) {
	version = "test"
	var gotAuth, gotOrigin string
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotAuth, gotOrigin = r.Header.Get("Authorization"), r.Header.Get("Origin")
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	target, _ := url.Parse(up.URL + "/api/v1/mcp")
	h := mcpServeHandler(target, "vk_ctx")
	for _, tc := range []struct {
		name    string
		origins []string
		want    int
	}{
		{"none", nil, 200},
		{"loopback", []string{"http://localhost:5173"}, 200},
		{"v6", []string{"http://[::1]:5173"}, 200},
		{"foreign", []string{"https://evil.example"}, 403},
		{"two", []string{"http://localhost:1", "http://localhost:2"}, 403},
		{"path", []string{"http://localhost:5173/"}, 403},
		{"noport", []string{"http://localhost"}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer other")
			for _, o := range tc.origins {
				req.Header.Add("Origin", o)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("code %d", rec.Code)
			}
			if tc.want == 200 && (gotAuth != "Bearer vk_ctx" || gotOrigin != "" || calls != 1) {
				t.Fatalf("auth %q origin %q calls %d", gotAuth, gotOrigin, calls)
			}
			if tc.want == 403 && calls != 0 {
				t.Fatal("forwarded")
			}
		})
	}
}
