package secrets

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

const hiddenText = "hidden-3f9a1c"

func assertHidden(t *testing.T, name, output string) {
	t.Helper()
	for _, form := range []string{hiddenText, fmt.Sprintf("%x", hiddenText), fmt.Sprintf("%X", hiddenText), strings.Trim(fmt.Sprintf("%d", []byte(hiddenText)), "[]")} {
		if strings.Contains(output, form) {
			t.Errorf("%s shows the hidden text", name)
		}
	}
}

func TestValueNeverPrints(t *testing.T) {
	type unexported struct {
		v     Value
		token Token
	}
	type exported struct {
		V     Value
		Token Token
	}
	value := NewValue([]byte(hiddenText))
	token := identity.NewToken(hiddenText, time.Unix(1, 0))
	things := map[string]any{
		"value": value, "pointer": &value, "token": token,
		"secret":     Secret{Fields: map[string]Value{"password": value}},
		"secrets":    []Secret{{Fields: map[string]Value{"password": value}}},
		"unexported": unexported{value, token}, "exported": &exported{value, token},
	}
	for name, thing := range things {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%b", "%o", "%c", "%U", "%t", "%p", "%z"} {
			assertHidden(t, name+" with "+verb, fmt.Sprintf(verb, thing))
		}
		assertHidden(t, name+" with Print", fmt.Sprint(thing))
		var log bytes.Buffer
		slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "k", thing)
		slog.New(slog.NewTextHandler(&log, nil)).Info("x", "k", thing)
		assertHidden(t, name+" with slog", log.String())
	}
	if got := fmt.Sprintf("%v %s", value, token); got != "[redacted] [redacted]" {
		t.Errorf("got %q", got)
	}

	for name, thing := range map[string]any{"value": value, "token": token, "secret": things["secret"], "exported": things["exported"]} {
		if out, err := json.Marshal(thing); err == nil {
			t.Errorf("%s: JSON gives %d bytes and no error", name, len(out))
		} else {
			assertHidden(t, name+" in the JSON error", err.Error())
		}
		if err := gob.NewEncoder(&bytes.Buffer{}).Encode(thing); err == nil {
			t.Errorf("%s: gob gives no error", name)
		}
	}
	if _, err := xml.Marshal(value); err == nil {
		t.Error("XML gives no error")
	}
	if _, err := value.MarshalText(); err == nil {
		t.Error("the text encoder gives no error")
	}

	revealed := value.Reveal()
	revealed[0] = 'X'
	if string(value.Reveal()) != hiddenText || value.Len() != len(hiddenText) {
		t.Error("a change of the revealed bytes changes the value")
	}
	if (Value{}).Reveal() != nil || (Value{}).Len() != 0 || (Token{}).Raw() != "" {
		t.Error("an empty value holds bytes")
	}
}
