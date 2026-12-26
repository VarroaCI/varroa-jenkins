package main

import (
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// The values of the search. They are generated stubs.
const (
	searchedText = "stub-mite-text <&> 40c1d2"
	searchedKey  = "stub mite first line 9a3e\nstub mite second line b7f0\n"
)

// searchForms answers each form in which a part of the mite can write a value.
func searchForms(t *testing.T) []string {
	t.Helper()
	forms := make([]string, 0, 16)
	for _, value := range []string{searchedText, searchedKey, "stub mite first line 9a3e", "stub mite second line b7f0"} {
		quoted, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		forms = append(forms, value, strings.Trim(string(quoted), `"`),
			base64.StdEncoding.EncodeToString([]byte(value)), base64.URLEncoding.EncodeToString([]byte(value)))
	}
	return forms
}

// valueHits names each place of the mite that holds a form.
func (m *secretsMite) valueHits(t *testing.T, forms []string) []string {
	t.Helper()
	places := map[string]string{"the log": m.log.String()}
	for _, dir := range []string{m.loopbackTokenDir, m.miteDir} {
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			places["the file "+filepath.Base(path)] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	m.gateway.mu.Lock()
	for _, msg := range m.gateway.sent {
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Error(err)
		}
		places["a message to the gateway"] += string(raw)
	}
	m.gateway.mu.Unlock()
	if places["the file "+loopbackTokenFileName] == "" || places["the log"] == "" || places["a message to the gateway"] == "" {
		t.Fatal("the search does not see each place")
	}
	var hits []string
	for place, text := range places {
		if slices.ContainsFunc(forms, func(form string) bool { return strings.Contains(text, form) }) {
			hits = append(hits, place)
		}
	}
	slices.Sort(hits)
	return hits
}

// TestNoSecretValueInTheMite reads declarations through the loopback, and also a
// refused one and one of a locked engine. No file of the mite, no log line, and no
// message to the gateway has a value. A planted value is found in each place.
func TestNoSecretValueInTheMite(t *testing.T) {
	m := newSecretsMite(t, nil)
	const path = secretstest.MountV2 + "/search"
	m.engine.Write(path, map[string]any{"text": searchedText, "key": searchedKey, "user": "deploy"})
	m.engine.Allow(secretstest.Rule{Role: "search", Paths: []string{path}})
	declare := func(id, kind string, fields map[string]string) v1alpha1.EngineCredential {
		return v1alpha1.EngineCredential{ID: id, Kind: kind, Use: v1alpha1.EngineCredentialUsePipeline, Encoding: "text", AllowedHosts: []string{"git.example.org"},
			From: v1alpha1.EngineRef{Engine: "main", Role: "search", Path: path, Fields: fields}}
	}
	noBase64 := declare("no-base64", v1alpha1.EngineCredentialSecretFile, map[string]string{"file": "text"})
	noBase64.Encoding = v1alpha1.EngineCredentialEncodingBase64
	m.sendDeclarations(t, "r1", map[string][]v1alpha1.EngineCredential{"payments": {
		declare("a-text", v1alpha1.EngineCredentialSecretText, map[string]string{"secret": "text"}),
		declare("a-login", v1alpha1.EngineCredentialUsernamePassword, map[string]string{"username": "user", "password": "text"}),
		declare("a-key", v1alpha1.EngineCredentialSSHPrivateKey, map[string]string{"username": "user", "privateKey": "key"}),
		noBase64,
	}})
	for id, want := range map[string]string{"a-text": searchedText, "a-login": searchedText, "a-key": searchedKey} {
		for _, lookup := range []string{lookupRun, lookupItem, lookupProject} {
			got := m.read(t, byID(id, func(b *secretsReadBody) { b.Lookup, b.Host = lookup, "git.example.org" }))
			value := base64.StdEncoding.EncodeToString([]byte(want))
			if !slices.ContainsFunc(got.Values, func(v secretsReadValue) bool { return v.Value == value }) {
				t.Errorf("%s with the lookup %s: reason %q, want the value", id, lookup, got.Reason)
			}
		}
	}
	if got := m.read(t, byID("no-base64", nil)); got.Reason != string(secrets.ReasonInvalidReference) || strings.Contains(got.Text, searchedText) {
		t.Errorf("reason %q and text %q", got.Reason, got.Text)
	}
	m.engine.SetLocked(true)
	if got := m.read(t, byID("a-text", nil)); got.Reason != string(secrets.ReasonEngineLocked) {
		t.Errorf("reason %q, want EngineLocked", got.Reason)
	}
	if _, _, err := m.call(t, http.MethodGet, "/v1/secrets/declarations", m.loopbackToken, ""); err != nil {
		t.Fatal(err)
	}
	m.sendStateSnapshot(t.Context())

	forms := searchForms(t)
	if hits := m.valueHits(t, forms); len(hits) != 0 {
		t.Fatalf("a value is in %q", hits)
	}

	for _, plant := range []func() string{
		func() string { m.Logger.Info(searchedText); return "the log" },
		func() string {
			if err := os.WriteFile(filepath.Join(m.loopbackTokenDir, "planted"), []byte(searchedKey), 0o600); err != nil {
				t.Fatal(err)
			}
			return "the file planted"
		},
		func() string {
			msg := &mitev1.MiteMessage{Message: &mitev1.MiteMessage_StateSnapshot{StateSnapshot: &mitev1.StateSnapshot{Status: searchedText}}}
			if err := m.send(msg); err != nil {
				t.Fatal(err)
			}
			return "a message to the gateway"
		},
	} {
		if place := plant(); !slices.Contains(m.valueHits(t, forms), place) {
			t.Errorf("the search does not find a value in %s", place)
		}
	}
}
