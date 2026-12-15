package oauthserver

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/redirect"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// MetadataFetcher fetches the Client ID Metadata Document of an https client
// ID. It gives an error that wraps store.ErrFetchBusy when it refuses a fetch
// for load. The server holds none while CIMD is off.
type MetadataFetcher interface {
	Fetch(ctx context.Context, url string) (*store.ClientInfo, error)
}

// The grant types that a client can declare.
var knownGrantTypes = []string{string(goidc.GrantAuthorizationCode), string(goidc.GrantRefreshToken)}

// clientLookup finds a client of any kind. The lookup of a dcr_ client does
// not depend on the DCR setting: that setting gates new registrations only.
type clientLookup struct {
	st      *store.Store
	static  map[string]store.ClientInfo
	fetcher MetadataFetcher
}

// parseStatic checks the static clients. A failure stops the start with an
// error that names the client ID. An empty GrantTypes means both grant types.
func parseStatic(list []StaticClient, extraSchemes []string) (map[string]store.ClientInfo, error) {
	out := make(map[string]store.ClientInfo, len(list))
	for _, c := range list {
		if c.ClientID == "" {
			return nil, errors.New("static client: empty clientId")
		}
		if strings.HasPrefix(c.ClientID, "dcr_") || strings.HasPrefix(c.ClientID, "https://") {
			return nil, fmt.Errorf("static client %q: the prefixes dcr_ and https:// are reserved", c.ClientID)
		}
		if _, dup := out[c.ClientID]; dup {
			return nil, fmt.Errorf("static client %q: listed twice", c.ClientID)
		}
		for _, u := range c.RedirectURIs {
			if err := redirect.Check(u, extraSchemes); err != nil {
				return nil, fmt.Errorf("static client %q: %w", c.ClientID, err)
			}
		}
		grantTypes := slices.Clone(c.GrantTypes)
		if len(grantTypes) == 0 {
			grantTypes = slices.Clone(knownGrantTypes)
		}
		for _, gt := range grantTypes {
			if !slices.Contains(knownGrantTypes, gt) {
				return nil, fmt.Errorf("static client %q: unknown grant type %q", c.ClientID, gt)
			}
		}
		out[c.ClientID] = store.ClientInfo{
			ID:           c.ClientID,
			Name:         c.ClientName,
			Kind:         "static",
			Verified:     true,
			RedirectURIs: slices.Clone(c.RedirectURIs),
			GrantTypes:   grantTypes,
		}
	}
	return out, nil
}

// lookup gives a new ClientInfo for each call and shares no slice. An unknown
// client gives goidc.ErrNotFound. A busy fetcher gives its error, and a store
// read error passes up.
func (c *clientLookup) lookup(ctx context.Context, id string) (*store.ClientInfo, error) {
	if info, ok := c.static[id]; ok {
		info.RedirectURIs = slices.Clone(info.RedirectURIs)
		info.GrantTypes = slices.Clone(info.GrantTypes)
		return &info, nil
	}
	switch {
	case strings.HasPrefix(id, "dcr_"):
		rec, _, err := c.st.Client(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil, goidc.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return &store.ClientInfo{
			ID:           rec.ClientID,
			Name:         rec.ClientName,
			Kind:         "dynamic",
			RedirectURIs: slices.Clone(rec.RedirectURIs),
			GrantTypes:   slices.Clone(rec.GrantTypes),
		}, nil
	case strings.HasPrefix(id, "https://"):
		if c.fetcher == nil {
			return nil, goidc.ErrNotFound
		}
		info, err := c.fetcher.Fetch(ctx, id)
		if errors.Is(err, store.ErrFetchBusy) {
			return nil, err
		}
		if err != nil || info == nil {
			return nil, goidc.ErrNotFound
		}
		u, err := url.Parse(id)
		if err != nil {
			return nil, goidc.ErrNotFound
		}
		out := *info
		out.ID = id
		out.Kind = "metadataDocument"
		out.Verified = true
		out.IDHost = strings.ToLower(u.Hostname())
		out.RedirectURIs = slices.Clone(info.RedirectURIs)
		out.GrantTypes = slices.Clone(info.GrantTypes)
		return &out, nil
	default:
		return nil, goidc.ErrNotFound
	}
}

// lookupCode gives the error page code of a failed lookup. Each error other
// than an unknown client is a store fault or a busy fetcher.
func lookupCode(err error) string {
	if errors.Is(err, goidc.ErrNotFound) {
		return "invalid_client"
	}
	return "temporarily_unavailable"
}
