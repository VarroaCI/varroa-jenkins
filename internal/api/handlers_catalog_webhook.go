package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// pushMatchesSource reports whether push moves the ref that a source with
// repoURL and revision tracks.
func pushMatchesSource(push forgeDelivery, repoURL, revision string) bool {
	if push.Ref == "" || push.Deleted || (push.After != "" && strings.Trim(push.After, "0") == "") {
		return false
	}
	path, err := bundle.RepoPath(repoURL)
	if err != nil || push.Repository.FullName == "" {
		return false
	}
	path, full := "/"+strings.ToLower(path), "/"+strings.ToLower(push.Repository.FullName)
	if !strings.HasSuffix(path, full) {
		return false
	}
	switch {
	case revision == "":
		return push.Repository.DefaultBranch != "" && push.Ref == branchRefPrefix+push.Repository.DefaultBranch
	case bundle.IsCommitSHA(revision):
		return false
	case strings.HasPrefix(revision, "refs/"):
		return push.Ref == revision
	default:
		return push.Ref == branchRefPrefix+revision || push.Ref == "refs/tags/"+revision
	}
}

// catalogDoorKey names one CatalogSource of the fleet.
type catalogDoorKey struct{ Cluster, Namespace, Name string }

// handleCatalogWebhook turns a signed push event into a sync request. The order
// of the checks is a contract: each refusal of the token, the source, and the
// signature gives the same answer and writes no log line.
func (s *Server) handleCatalogWebhook(w http.ResponseWriter, r *http.Request, token string, key catalogDoorKey) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "405 method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
	if err != nil {
		http.Error(w, "400 bad request", http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBodyBytes {
		http.Error(w, "413 request too large", http.StatusRequestEntityTooLarge)
		return
	}
	unavailable := func() { http.Error(w, "503 service unavailable", http.StatusServiceUnavailable) }
	if s.deps.Brood == nil || s.deps.ConfigBrood == nil {
		unavailable()
		return
	}
	clusters, err := s.deps.Brood.Clusters(r.Context())
	if err != nil {
		unavailable()
		return
	}
	if !slices.ContainsFunc(clusters, func(c ClusterInfo) bool { return c.Name == key.Cluster }) {
		writeWakeError(w, http.StatusUnauthorized)
		return
	}
	door, err := s.deps.ConfigBrood.CatalogDoor(r.Context(), key.Cluster, key.Namespace, key.Name, token)
	if isBroodNotFound(err) {
		writeWakeError(w, http.StatusUnauthorized)
		return
	}
	if err != nil {
		unavailable()
		return
	}
	forge := identifyForge(r)
	if (forge != "github" && forge != "gitea") || door.Secret == "" || !verifyForgeSignature(r, forge, body, door.Secret) {
		writeWakeError(w, http.StatusUnauthorized)
		return
	}
	if forgeEventName(forge, r.Header) != "push" {
		writeWebhookStatus(w, http.StatusOK, "ignored")
		return
	}
	var push forgeDelivery
	if json.Unmarshal(body, &push) != nil {
		http.Error(w, "400 bad request", http.StatusBadRequest)
		return
	}
	if !pushMatchesSource(push, door.RepoURL, door.Revision) {
		writeWebhookStatus(w, http.StatusOK, "ignored")
		return
	}
	if !s.catalogWebhooks.allow(key, time.Now()) {
		http.Error(w, "429 too many requests", http.StatusTooManyRequests)
		return
	}
	err = s.deps.ConfigBrood.SyncCatalogSource(r.Context(), key.Cluster, bus.CatalogSyncRequest{
		Namespace: key.Namespace, Name: key.Name, Trigger: bus.CatalogSyncTriggerWebhook,
	})
	if isBroodNotFound(err) {
		writeWakeError(w, http.StatusUnauthorized)
		return
	}
	if err != nil {
		unavailable()
		return
	}
	s.deps.Logger.Info("catalog webhook accepted", "cluster", key.Cluster, "namespace", key.Namespace,
		"name", key.Name, "forge", forge, "delivery", deriveDeliveryID(r, forge))
	writeWebhookStatus(w, http.StatusAccepted, "accepted")
}

func isBroodNotFound(err error) bool {
	var be *BroodError
	return errors.As(err, &be) && be.Code == bus.CodeNotFound
}

func writeWebhookStatus(w http.ResponseWriter, code int, status string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(`{"status":"` + status + `"}`))
}
