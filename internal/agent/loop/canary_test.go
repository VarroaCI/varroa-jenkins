package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/anthropic"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/openaicompat"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/providertest"
)

const canaryKey = "CANARY-PROV-7f3a91c2"

// TestCanaryKeyStaysInAdapter runs a full session through the real adapter
// against a scripted endpoint. The provider key may appear only in the
// Authorization header of the provider call. It must not reach the stored
// transcript, the log output, or the recorded request bodies.
func TestCanaryKeyStaysInAdapter(t *testing.T) {
	srv := providertest.New(providertest.Script{Turns: []providertest.Turn{
		{ToolCalls: []providertest.ScriptCall{{ID: "c1", Name: "get_run", Arguments: json.RawMessage(`{"run":"r1"}`)}}},
		{Text: "The stage failed."},
	}})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	f := newFixture(t)
	adapter := openaicompat.New(ts.URL+"/v1", ts.Client())
	var logs bytes.Buffer
	f.cfg.Provider = adapter
	f.cfg.Key = provider.NewKey([]byte(canaryKey))
	f.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.cfg.Model = "varroa-smoke"

	if err := Run(context.Background(), f.cfg, TriggerStart); err != nil {
		t.Fatal(err)
	}
	if s := f.session(t); s.State != agent.StateCompleted {
		t.Fatalf("state = %s, want completed", s.State)
	}

	evs, err := f.st.Events(context.Background(), f.id, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if strings.Contains(string(e.Payload), canaryKey) {
			t.Errorf("provider key in event %s: %s", e.Type, e.Payload)
		}
	}
	if strings.Contains(logs.String(), canaryKey) {
		t.Errorf("provider key in logs: %s", logs.String())
	}

	reqs := srv.Requests()
	if len(reqs) == 0 {
		t.Fatal("no provider request was recorded")
	}
	sawHeader := false
	for _, r := range reqs {
		if strings.Contains(string(r.Body), canaryKey) {
			t.Errorf("provider key in a request body")
		}
		if strings.Contains(r.Header.Get("Authorization"), canaryKey) {
			sawHeader = true
		}
	}
	if !sawHeader {
		t.Error("the key never reached the Authorization header")
	}
}

// TestCanaryKeyInProviderErrorStaysOut runs a session against an endpoint that
// repeats the key in its error. The log keeps the other text of the error.
func TestCanaryKeyInProviderErrorStaysOut(t *testing.T) {
	status := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, body, http.StatusUnauthorized) }
	}
	chat := func(url string) provider.Provider { return openaicompat.New(url, nil) }
	messages := func(url string) provider.Provider { return anthropic.New(url, nil) }
	// A redirect address that does not parse stays in the error of the HTTP client.
	redirect := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://[bad/"+canaryKey)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	// An adapter reads 512 bytes, so the answer stops inside the key.
	cut := strings.Repeat("x", 500-len("bad ")) + "bad " + canaryKey
	for _, tc := range []struct {
		name    string
		adapter func(url string) provider.Provider
		answer  http.HandlerFunc
	}{
		{"chat status", chat, status("bad " + canaryKey)},
		{"chat cut answer", chat, status(cut)},
		{"chat redirect", chat, redirect},
		{"messages status", messages, status("bad " + canaryKey)},
		{"messages cut answer", messages, status(cut)},
		{"messages redirect", messages, redirect},
		{"messages stream", messages, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("event: error\ndata: {\"error\":{\"message\":\"bad " + canaryKey + "\"}}\n\n"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(tc.answer)
			defer ts.Close()
			f := newFixture(t)
			var logs bytes.Buffer
			f.cfg.Provider = tc.adapter(ts.URL)
			f.cfg.Key = provider.NewKey([]byte(canaryKey))
			f.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			if err := Run(t.Context(), f.cfg, TriggerStart); err != nil {
				t.Fatal(err)
			}
			if s := f.session(t); s.State != agent.StateFailed {
				t.Fatalf("state = %s, want failed", s.State)
			}
			if out := logs.String(); strings.Contains(out, canaryKey[:8]) || !strings.Contains(out, "bad") || !strings.Contains(out, "***") {
				t.Errorf("log = %s, want the error text with no key", out)
			}
			evs, err := f.st.Events(t.Context(), f.id, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range evs {
				if strings.Contains(string(e.Payload), canaryKey[:8]) {
					t.Errorf("provider key in event %s: %s", e.Type, e.Payload)
				}
			}
		})
	}
}
