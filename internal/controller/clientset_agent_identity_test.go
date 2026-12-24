package controller

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// captureDefaultWarnings sends the default slog logger to a buffer at WARN
// level for the duration of the test. ClientsetClient logs through the
// default logger, so the test must not run in parallel.
func captureDefaultWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestCreateServiceAccount_ExistingIsQuiet(t *testing.T) {
	cs := fake.NewSimpleClientset()
	c := &ClientsetClient{clientset: cs}
	ctx := context.Background()
	if err := c.CreateServiceAccount(ctx, "varroa-agent-alpha", "cells"); err != nil {
		t.Fatalf("first create: %v", err)
	}
	logs := captureDefaultWarnings(t)
	if err := c.CreateServiceAccount(ctx, "varroa-agent-alpha", "cells"); err != nil {
		t.Fatalf("second create: %v", err)
	}
	if logs.Len() != 0 {
		t.Fatalf("second create logged a warning: %s", logs.String())
	}
	if _, err := cs.CoreV1().ServiceAccounts("cells").Get(ctx, "varroa-agent-alpha", metav1.GetOptions{}); err != nil {
		t.Fatalf("ServiceAccount missing after create: %v", err)
	}
}
