package oauthserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// fakeFetcher answers each fetch with info and err, and counts the calls.
type fakeFetcher struct {
	info  *store.ClientInfo
	err   error
	calls int
}

func (f *fakeFetcher) Fetch(context.Context, string) (*store.ClientInfo, error) {
	f.calls++
	return f.info, f.err
}

// activeDCR creates a pending dynamic client and moves it to active, as the
// callback does at its first grant.
func activeDCR(t *testing.T, st *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	rec := &store.ClientRecord{ClientID: id, ClientName: "Dyn", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now()}
	if err := st.CreatePending(ctx, rec); err != nil {
		t.Fatalf("create pending: %v", err)
	}
	tx := &store.Tx{Route: "callback"}
	release, err := st.HoldGrants(store.ContextWithTx(ctx, tx), tx)
	if err != nil {
		t.Fatalf("hold grants: %v", err)
	}
	defer release()
	if err := st.Move(ctx, tx, rec); err != nil {
		t.Fatalf("move: %v", err)
	}
}

func TestClientLookup(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t, store.Config{})
	static, err := parseStatic([]StaticClient{{
		ClientID: "static1", ClientName: "Static", RedirectURIs: []string{"http://127.0.0.1/cb"},
	}}, nil)
	if err != nil {
		t.Fatalf("parseStatic: %v", err)
	}
	// The lookup of a dcr_ client does not depend on the DCR setting, so no
	// test here sets it.
	lk := &clientLookup{st: st, static: static}

	t.Run("static client", func(t *testing.T) {
		info, err := lk.lookup(ctx, "static1")
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if info.Kind != "static" || !info.Verified || info.Name != "Static" {
			t.Fatalf("info = %+v", info)
		}
		if len(info.GrantTypes) != 2 {
			t.Fatalf("grant types %v, want both", info.GrantTypes)
		}
		info.RedirectURIs[0] = "http://changed/cb"
		again, _ := lk.lookup(ctx, "static1")
		if again.RedirectURIs[0] != "http://127.0.0.1/cb" {
			t.Fatal("a lookup shares the static redirect list")
		}
	})

	t.Run("pending dynamic client", func(t *testing.T) {
		rec := &store.ClientRecord{ClientID: "dcr_pending", ClientName: "P", RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}, CreatedAt: time.Now()}
		if err := st.CreatePending(ctx, rec); err != nil {
			t.Fatalf("create pending: %v", err)
		}
		info, err := lk.lookup(ctx, "dcr_pending")
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if info.Kind != "dynamic" || info.Verified || info.IDHost != "" {
			t.Fatalf("info = %+v", info)
		}
	})

	t.Run("active dynamic client", func(t *testing.T) {
		activeDCR(t, st, "dcr_active")
		info, err := lk.lookup(ctx, "dcr_active")
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if info.Kind != "dynamic" || info.Verified {
			t.Fatalf("info = %+v", info)
		}
	})

	t.Run("tombstone", func(t *testing.T) {
		activeDCR(t, st, "dcr_gone")
		if err := st.WriteTombstone(ctx, "dcr_gone"); err != nil {
			t.Fatalf("tombstone: %v", err)
		}
		_, err := lk.lookup(ctx, "dcr_gone")
		if !errors.Is(err, goidc.ErrNotFound) {
			t.Fatalf("lookup of a tombstone = %v, want goidc.ErrNotFound", err)
		}
	})

	t.Run("unknown dynamic client", func(t *testing.T) {
		_, err := lk.lookup(ctx, "dcr_nobody")
		if !errors.Is(err, goidc.ErrNotFound) {
			t.Fatalf("lookup = %v, want goidc.ErrNotFound", err)
		}
	})

	t.Run("store read error", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := lk.lookup(canceled, "dcr_active")
		if err == nil || errors.Is(err, goidc.ErrNotFound) {
			t.Fatalf("lookup = %v, want a read error", err)
		}
		if got := lookupCode(err); got != "temporarily_unavailable" {
			t.Fatalf("lookupCode = %q, want temporarily_unavailable", got)
		}
	})

	t.Run("https client with no fetcher", func(t *testing.T) {
		_, err := lk.lookup(ctx, "https://client.example/meta.json")
		if !errors.Is(err, goidc.ErrNotFound) {
			t.Fatalf("lookup = %v, want goidc.ErrNotFound", err)
		}
	})

	t.Run("fetcher busy", func(t *testing.T) {
		busy := &clientLookup{st: st, static: static, fetcher: &fakeFetcher{err: fmt.Errorf("fetch: %w", store.ErrFetchBusy)}}
		_, err := busy.lookup(ctx, "https://client.example/meta.json")
		if !errors.Is(err, store.ErrFetchBusy) {
			t.Fatalf("lookup = %v, want ErrFetchBusy", err)
		}
		if got := lookupCode(err); got != "temporarily_unavailable" {
			t.Fatalf("lookupCode = %q, want temporarily_unavailable", got)
		}
	})

	t.Run("fetcher fails", func(t *testing.T) {
		failing := &clientLookup{st: st, static: static, fetcher: &fakeFetcher{err: errors.New("refused")}}
		_, err := failing.lookup(ctx, "https://client.example/meta.json")
		if !errors.Is(err, goidc.ErrNotFound) {
			t.Fatalf("lookup = %v, want goidc.ErrNotFound", err)
		}
		if got := lookupCode(err); got != "invalid_client" {
			t.Fatalf("lookupCode = %q, want invalid_client", got)
		}
	})

	t.Run("fetcher succeeds", func(t *testing.T) {
		f := &fakeFetcher{info: &store.ClientInfo{
			Name: "Doc", RedirectURIs: []string{"https://client.example/cb"}, GrantTypes: []string{"authorization_code"},
		}}
		ok := &clientLookup{st: st, static: static, fetcher: f}
		info, err := ok.lookup(ctx, "https://Client.Example/meta.json")
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		if info.Kind != "metadataDocument" || !info.Verified || info.Name != "Doc" {
			t.Fatalf("info = %+v", info)
		}
		if info.ID != "https://Client.Example/meta.json" || info.IDHost != "client.example" {
			t.Fatalf("ID %q, IDHost %q", info.ID, info.IDHost)
		}
		if f.calls != 1 {
			t.Fatalf("fetch calls %d, want 1", f.calls)
		}
	})

	t.Run("other prefix", func(t *testing.T) {
		_, err := lk.lookup(ctx, "other-client")
		if !errors.Is(err, goidc.ErrNotFound) {
			t.Fatalf("lookup = %v, want goidc.ErrNotFound", err)
		}
	})

	t.Run("static redirect URI that fails the rules stops the start", func(t *testing.T) {
		_, err := parseStatic([]StaticClient{{
			ClientID: "bad-client", RedirectURIs: []string{"http://evil.example/cb"},
		}}, nil)
		if err == nil || !strings.Contains(err.Error(), "bad-client") {
			t.Fatalf("parseStatic = %v, want an error that names the client", err)
		}
	})
}
