package identity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-jose/go-jose/v4"
)

var testNow = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

func mintKeys(t *testing.T) map[string][]byte {
	t.Helper()
	data, err := MintKeys(testNow)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func rotateKeys(t *testing.T, data map[string][]byte, now time.Time) map[string][]byte {
	t.Helper()
	out, err := RotateKeys(data, now)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func publicKeys(t *testing.T, data map[string][]byte) []PublicKey {
	t.Helper()
	keys, err := PublicKeysOf(data)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// mount writes one version of the files and moves the link ..data to it, as the
// kubelet does.
func mount(t *testing.T, dir string, data map[string][]byte) {
	t.Helper()
	version, err := os.MkdirTemp(dir, "..version")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range data {
		if err := os.WriteFile(filepath.Join(version, name), text, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "..new")
	if err := os.Symlink(version, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(link, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
}

func parseToken(t *testing.T, token Token) *jose.JSONWebSignature {
	t.Helper()
	signed, err := jose.ParseSigned(token.Raw(), []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestThumbprint(t *testing.T) {
	// The example of RFC 7638, section 3.1.
	n, err := base64.RawURLEncoding.DecodeString("0vx7agoebGcQSuuPiLJXZptN9nndrQmbXEps2aiAFbWhM78LhWx4cbbfAAtVT86zwu1RK7aPFFxuhDR1L6tSoc_BJECPebWKRXjBZCiFV4n3oknjhMstn64tZ_2W-5JsGY4Hc5n9yBXArwl93lqt7_RN5w6Cf0h4QyQ5v-65YGjQR0_FDW2QvzqY368QQMicAtaSqzs8KJZgnYb9c7d0zgdAZHzu6qMQvRL5hajrn1n91CbOpbISD08qNLyrdkt-bFTWhAI4vMQFh6WeZu0fM4lFd2NcRwr3XPksINHaQ-G_xBniIqbw0Ls1jF44-csFCur-kEgU8awapJzKnqDKgw")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Thumbprint(&rsa.PublicKey{N: new(big.Int).SetBytes(n), E: 65537})
	if err != nil || got != "NzbLsXh8uDCcd-6MNwXF4W_7noWXFZAfHkxZsRGC9Xs" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := Thumbprint("no key"); err == nil {
		t.Error("a text has a thumbprint")
	}
}

func TestMintAndRotate(t *testing.T) {
	first := mintKeys(t)
	before := publicKeys(t, first)
	if len(before) != 2 || before[0].State != StateCurrent || before[1].State != StateNext ||
		before[0].KID == before[1].KID || !before[0].Since.Equal(testNow) {
		t.Fatalf("new keys %+v", before)
	}
	copied := maps.Clone(first)
	later := testNow.Add(time.Hour)
	second := rotateKeys(t, first, later)
	if !maps.EqualFunc(first, copied, bytes.Equal) {
		t.Error("the rotation changed its input")
	}
	after := publicKeys(t, second)
	if len(after) != 3 || after[0].KID != before[1].KID || after[2].KID != before[0].KID || after[2].State != StatePrevious ||
		after[1].KID == before[0].KID || after[1].KID == before[1].KID || !after[0].Since.Equal(later) {
		t.Errorf("keys %+v after %+v", after, before)
	}
	if block, _ := pem.Decode(second[FilePrevious]); block == nil || block.Type != "PUBLIC KEY" {
		t.Error("the file of the previous key holds more than a public key")
	}
	third := publicKeys(t, rotateKeys(t, second, later))
	if len(third) != 3 || third[2].KID != after[0].KID {
		t.Errorf("keys %+v after a second rotation", third)
	}
}

func TestKeyFilesRefused(t *testing.T) {
	good := rotateKeys(t, mintKeys(t), testNow)
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	curve, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	private := func(key any) []byte {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	for name, c := range map[string]struct {
		file string
		text []byte
	}{
		"no current key":            {FileCurrent, nil},
		"no text of a key":          {FileCurrent, []byte("hidden-text")},
		"a small key":               {FileNext, private(small)},
		"another type":              {FileNext, private(curve)},
		"a cut key":                 {FileNext, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("hidden-text")})},
		"a public key as current":   {FileCurrent, good[FilePrevious]},
		"a private key as previous": {FilePrevious, good[FileCurrent]},
		"one key two times":         {FileNext, good[FileCurrent]},
		"no time":                   {FileRotatedAt, []byte("hidden-text")},
	} {
		data := maps.Clone(good)
		if data[c.file] = c.text; c.text == nil {
			delete(data, c.file)
		}
		_, err := PublicKeysOf(data)
		var file *FileError
		if !errors.As(err, &file) || file.File != c.file || strings.Contains(err.Error(), "hidden") {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := RotateKeys(data, testNow); err == nil {
			t.Errorf("%s: a rotation replaces the keys", name)
		}
	}
}

// TestRotationKeepsStaticKeys signs all the time while the files rotate. The
// verifier holds only the two keys from before the rotation, as an engine with
// static keys does.
func TestRotationKeepsStaticKeys(t *testing.T) {
	first := mintKeys(t)
	second := rotateKeys(t, first, testNow)
	static := map[string]any{}
	for _, k := range publicKeys(t, first) {
		key, err := parsePublic([]byte(k.PEM))
		if err != nil {
			t.Fatal(err)
		}
		static[k.KID] = key
	}
	dir := t.TempDir()
	mount(t, dir, first)
	synctest.Test(t, func(t *testing.T) {
		set, err := LoadKeySet(dir)
		if err != nil {
			t.Fatal(err)
		}
		go set.Run(t.Context(), slog.New(slog.DiscardHandler))
		used := map[string]int{}
		for i := range 150 {
			if i == 50 {
				mount(t, dir, second)
			}
			token, err := set.Sign(map[string]any{"sub": "x"}, time.Now().Add(Life))
			if err != nil {
				t.Fatal(err)
			}
			signed := parseToken(t, token)
			kid := signed.Signatures[0].Header.KeyID
			if _, err := signed.Verify(static[kid]); err != nil {
				t.Fatalf("identity %d has the key %s: %v", i, kid, err)
			}
			used[kid]++
			time.Sleep(200 * time.Millisecond)
		}
		if len(used) != 2 {
			t.Errorf("used keys %v, want the current key from before and after the rotation", used)
		}
	})
}

func TestBrokenFileKeepsKey(t *testing.T) {
	first := mintKeys(t)
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		set, err := LoadKeySet(dir)
		if err == nil || set == nil {
			t.Fatalf("an empty directory gives %v, %v, want a set and an error", set, err)
		}
		if _, err := set.Sign(nil, time.Now()); !errors.Is(err, ErrNoKey) {
			t.Errorf("sign with no key: %v", err)
		}
		var logs bytes.Buffer
		go set.Run(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))
		kidAfter := func(data map[string][]byte) string {
			t.Helper()
			mount(t, dir, data)
			// Two passes show that one problem gives one log line.
			time.Sleep(2*reloadInterval + time.Second)
			synctest.Wait()
			token, err := set.Sign(map[string]any{"sub": "x"}, time.Now().Add(Life))
			if err != nil {
				t.Fatal(err)
			}
			return parseToken(t, token).Signatures[0].Header.KeyID
		}
		good := kidAfter(first)
		logs.Reset()
		for name, text := range map[string]string{FileCurrent: "no key", FileRotatedAt: ""} {
			broken := maps.Clone(first)
			broken[name] = []byte(text)
			if got := kidAfter(broken); got != good || len(set.PublicKeys()) != 2 {
				t.Errorf("a broken file %s changes the key from %s to %s", name, good, got)
			}
		}
		if n := strings.Count(logs.String(), "level=WARN"); n != 2 {
			t.Errorf("%d warnings for two problems", n)
		}
		second := rotateKeys(t, first, testNow)
		if got := kidAfter(second); got != publicKeys(t, second)[0].KID {
			t.Errorf("the key %s signs after good files", got)
		}
	})
}

// TestKeySetPrintsNoKey searches each printed form for the private numbers.
func TestKeySetPrintsNoKey(t *testing.T) {
	data := mintKeys(t)
	dir := t.TempDir()
	mount(t, dir, data)
	set, err := LoadKeySet(dir)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseRing(data)
	if err != nil {
		t.Fatal(err)
	}
	type outer struct {
		Set   *KeySet
		inner *KeySet
		ring  ring
	}
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	for _, v := range []any{set, outer{set, set, parsed}, &outer{set, set, parsed}, parsed, &parsed} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			_, _ = fmt.Fprintf(&out, verb+"\n", v)
		}
		log.Info("set", "value", v)
	}
	if set.String() != redacted {
		t.Error("String prints more than [redacted]")
	}
	if _, err := json.Marshal(set); err == nil {
		t.Error("a key set has a JSON form")
	}
	for _, file := range []string{FileCurrent, FileNext} {
		key, err := parsePrivate(data, file)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		for i, number := range []*big.Int{key.D, key.Primes[0], key.Primes[1]} {
			for _, form := range []string{number.String(), number.Text(16), strings.Trim(fmt.Sprint(number.Bits()), "[]")} {
				if strings.Contains(out.String(), form) {
					t.Errorf("the output holds the private number %d of %s", i, file)
				}
			}
		}
		if strings.Contains(out.String(), base64.StdEncoding.EncodeToString(der)[:64]) || strings.Contains(out.String(), "BEGIN PRIVATE") {
			t.Errorf("the output holds the text of %s", file)
		}
	}
}
