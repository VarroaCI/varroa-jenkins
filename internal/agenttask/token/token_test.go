package token

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	agenttoken "github.com/varroaci/varroa-jenkins/internal/tenantagent/token"
)

func TestMint(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	sid := uuid.MustParse("019a0000-0000-7000-8000-000000000001")
	const principal = "agent:ns-a/tenant-a/tasks/review"
	raw, exp, err := Mint([]byte(strings.Repeat("k", 32)), principal, "uid-1", sid, now)
	if err != nil || !exp.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("expiry = %v, error = %v", exp, err)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		t.Fatalf("the token has %d parts", len(parts))
	}
	decode := func(seg string, into any) {
		t.Helper()
		b, err := base64.RawURLEncoding.DecodeString(seg)
		if err == nil {
			err = json.Unmarshal(b, into)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var hdr struct{ Alg, Kid string }
	var c agenttoken.Claims
	decode(parts[0], &hdr)
	decode(parts[1], &c)
	if hdr.Alg != "HS256" || hdr.Kid != "agent-task-v1" {
		t.Errorf("header = %+v", hdr)
	}
	if c.Aud != "varroa-agent-task" || c.Sub != principal || c.UID != "uid-1" || c.SID != sid.String() ||
		c.Iat != now.Unix() || c.Exp != exp.Unix() || c.Iss == "" || c.JTI == "" {
		t.Errorf("claims = %+v", c)
	}
	if _, _, err := Mint([]byte("short"), principal, "uid-1", sid, now); err == nil {
		t.Error("a short key gave a token")
	}
}
