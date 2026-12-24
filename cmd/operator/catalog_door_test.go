package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// doorSecretClient serves the one webhook Secret of the door test.
type doorSecretClient struct {
	labels map[string]string
	data   map[string][]byte
}

func (c doorSecretClient) GetConfigMap(context.Context, string, string) (map[string]string, error) {
	return nil, nil
}

func (c doorSecretClient) GetSecret(context.Context, string, string) (map[string][]byte, error) {
	return nil, nil
}

func (c doorSecretClient) GetSecretAnnotations(context.Context, string, string) (map[string]string, error) {
	return nil, nil
}

func (c doorSecretClient) ReadSecretMeta(context.Context, string, string) (map[string]string, map[string][]byte, bool, error) {
	return c.labels, c.data, true, nil
}

// TestCatalogDoorAnswersOverNATS pins that the door subject answers a valid
// token with the signing secret over core NATS.
func TestCatalogDoorAnswersOverNATS(t *testing.T) {
	store := crdstore.NewFake()
	crdstore.MustSeed(store, &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "git-src", Namespace: "tenant-a", UID: types.UID("u1")},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL: "https://forge.example.com/org/catalog",
			Webhook: &v1alpha1.CatalogSourceWebhookSpec{Enabled: true},
		},
	})
	client := doorSecretClient{
		labels: map[string]string{v1alpha1.CatalogWebhookUIDLabel: "u1"},
		data:   map[string][]byte{"token": []byte("tok-123"), "secret": []byte("sig-456")},
	}
	r := &operatorCommandRunner{
		cluster:    "core",
		logger:     slog.Default(),
		configCrud: controller.NewConfigCRUD(client, store, nil, "", slog.Default()),
	}
	subject := bus.OperatorCatalogSubject("core", "sourcedoor")
	req := mustJSON(t, bus.CatalogDoorRequest{Namespace: "tenant-a", Name: "git-src", Token: "tok-123"})

	conn := startApproveRunner(t, func(ctx context.Context, conn *bus.Conn) error {
		stop, err := serveCommandResponders(conn, "operator-workers", r.commandResponders(ctx), r.logger)
		if err != nil {
			return err
		}
		<-ctx.Done()
		stop()
		return nil
	})
	waitSubscribed(t, conn, subject, req)

	msg, err := conn.Request(subject, req, 10*time.Second)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	var resp bus.CatalogDoorResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		t.Fatalf("reply is not JSON: %v", err)
	}
	if resp.Code != "" || resp.Secret != "sig-456" {
		t.Fatalf("reply code = %q, secret matches = %v", resp.Code, resp.Secret == "sig-456")
	}
}
