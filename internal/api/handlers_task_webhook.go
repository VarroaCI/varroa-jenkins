package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	taskaccept "github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
)

const (
	// maxTaskWebhookBody bounds the body of a task webhook.
	maxTaskWebhookBody = 64 << 10
	// taskWebhookLimit is the number of accepted requests of one task in
	// taskWebhookWindow, in one BFF replica.
	taskWebhookLimit  = 60
	taskWebhookWindow = time.Minute
	// taskWebhookIdle is the age at which an entry without a request goes away.
	taskWebhookIdle = 10 * time.Minute
)

// taskWebhookLimiter counts the accepted requests of each task in the last
// minute. A token bucket would accept its burst and its refill in the first
// minute, which is about two times the limit.
type taskWebhookLimiter struct {
	mu    sync.Mutex
	tasks map[types.NamespacedName][]time.Time
	swept time.Time
}

// allow counts one request, or reports false at the limit.
func (l *taskWebhookLimiter) allow(key types.NamespacedName, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tasks == nil {
		l.tasks = map[types.NamespacedName][]time.Time{}
	}
	if now.Sub(l.swept) >= taskWebhookIdle {
		l.swept = now
		for k, times := range l.tasks {
			if len(times) == 0 || now.Sub(times[len(times)-1]) >= taskWebhookIdle {
				delete(l.tasks, k)
			}
		}
	}
	times := slices.DeleteFunc(l.tasks[key], func(at time.Time) bool { return now.Sub(at) >= taskWebhookWindow })
	ok := len(times) < taskWebhookLimit
	if ok {
		times = append(times, now)
	}
	l.tasks[key] = times
	return ok
}

// handleTaskWebhook starts a run of a task with a webhook trigger from the tenant
// door. It answers each refusal of the tokens before it names a task. It wakes no
// cell, stores nothing in the webhook stream, and publishes no activity event,
// because an event would show the request to each reader of the feed.
func (s *Server) handleTaskWebhook(w http.ResponseWriter, r *http.Request, token, tenant, task string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "405 method not allowed", http.StatusMethodNotAllowed)
		return
	}
	unavailable := func() { http.Error(w, "503 service unavailable", http.StatusServiceUnavailable) }
	if s.deps.Brood == nil {
		unavailable()
		return
	}
	door, _, status := s.openTenantDoor(r.Context(), token, tenant)
	if status == http.StatusUnauthorized {
		writeWakeError(w, status)
		return
	}
	if status != http.StatusOK {
		unavailable()
		return
	}
	secret := door.Status.Pipelines.WebhookSecret
	if secret == "" {
		// The placement pass has not minted the secret yet.
		unavailable()
		return
	}
	if !constantTimeEqual(r.Header.Get("X-Varroa-Token"), secret) {
		writeWakeError(w, http.StatusUnauthorized)
		return
	}

	if s.deps.AgentTaskSource == nil || !s.deps.AgentTaskSource.Synced() {
		unavailable()
		return
	}
	in := s.deps.AgentTaskSource.Snapshot()
	t, ok := taskaccept.Resolve(in, tenant, task)
	index := -1
	if ok && taskaccept.Enabled(t) {
		index = slices.IndexFunc(t.Spec.Triggers, func(tr v1alpha1.AgentTaskTrigger) bool {
			return tr.Type == v1alpha1.AgentTaskTriggerWebhook
		})
	}
	// The door proved the credentials of one Tenant object. The cache can hold
	// another object of the name for a moment.
	present := pipelinesTenantObject(in, tenant)
	if index < 0 || present == nil || present.UID != door.UID {
		http.Error(w, "404 not found", http.StatusNotFound)
		return
	}
	if !s.taskWebhooks.allow(taskaccept.KeyOf(t), time.Now()) {
		http.Error(w, "429 too many requests", http.StatusTooManyRequests)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxTaskWebhookBody+1))
	if err != nil {
		http.Error(w, "400 bad request", http.StatusBadRequest)
		return
	}
	if len(body) > maxTaskWebhookBody {
		http.Error(w, "413 request too large", http.StatusRequestEntityTooLarge)
		return
	}
	delivery := strings.TrimSpace(r.Header.Get("X-Varroa-Delivery"))
	if delivery == "" {
		sum := sha256.Sum256(body)
		delivery = hex.EncodeToString(sum[:])
	}
	var input any
	if json.Unmarshal(body, &input) != nil {
		input = string(body)
	}
	if serr := s.startAgentTask(r.Context(), startreq.StartRequest{
		Namespace: t.Namespace, Name: t.Name, Tenant: tenant, TenantUID: present.UID,
		TriggerType: v1alpha1.AgentTaskTriggerWebhook, TriggerIndex: index,
		TriggerKey: startreq.WebhookKey(t.UID, delivery), Inputs: map[string]any{"body": input},
	}); serr != nil {
		if serr.Status == http.StatusRequestEntityTooLarge {
			http.Error(w, "413 request too large", serr.Status)
			return
		}
		unavailable()
		return
	}
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"status":"accepted"}`))
}
