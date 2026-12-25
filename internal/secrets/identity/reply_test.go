package identity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// TestReplyPrintsNoToken pins that only EncodeReply writes the token.
func TestReplyPrintsNoToken(t *testing.T) {
	const text = "signed-text-7d1f"
	r := Reply{Token: NewToken(text, time.Now())}
	var log bytes.Buffer
	for _, logger := range []*slog.Logger{slog.New(slog.NewTextHandler(&log, nil)), slog.New(slog.NewJSONHandler(&log, nil))} {
		logger.Info("reply", "value", r, "pointer", &r, "token", r.Token)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s", r, r, r, r), fmt.Sprintf("%v %+v", &r, &r), log.String(), string(raw)} {
		if strings.Contains(out, text) {
			t.Errorf("the output holds the token")
		}
	}
	message, err := EncodeReply(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(message, []byte(text)) {
		t.Error("the message holds no token")
	}
	if _, err := DecodeReply([]byte(`{"token":"` + text + ``)); err == nil || strings.Contains(err.Error(), text) {
		t.Error("the error of a bad message is absent or holds a part of it")
	}
}
