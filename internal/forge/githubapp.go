package forge

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The life of the App token is appTokenBackdate plus appTokenAhead, which is ten
// minutes. GitHub refuses an end more than ten minutes after its own time.
const (
	appTokenBackdate = 60 * time.Second
	appTokenAhead    = 9 * time.Minute
)

// Errors of InstallationToken. Each one has a fixed text, because the error of a
// parser can hold a part of the key.
var (
	ErrAppKey = errors.New("forge: the App ID or the private key of the GitHub App is not valid")
	// ErrAppAPIBase refuses an App whose API address is not the one of the host.
	// The App token must not go to another host.
	ErrAppAPIBase = errors.New("forge: the API address of the GitHub App is not the address of the forge host")
	// ErrNoInstallation is an ErrNotFound: the App cannot see the repository.
	ErrNoInstallation = fmt.Errorf("%w: the GitHub App has no installation for the repository", ErrNotFound)
	errAppAnswer      = errors.New("forge: the answer has no installation token")
)

// appIDPattern accepts the number of an App and its client ID.
var appIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// AppKey is the identity of a GitHub App.
type AppKey struct {
	AppID string
	// PrivateKey is the PEM text of the key, in the form PKCS#1 or PKCS#8.
	PrivateKey Token
	// Owner is the account of the installation, or "" for the owner of the
	// repository.
	Owner string
	// APIBase is the API address, or "" for the one of the host.
	APIBase string
}

// InstallationToken returns a token of the installation that covers r. The token is
// for r alone. now is the present time, for the life of the App token. An error holds
// no key, no token, and no text of the forge.
func InstallationToken(ctx context.Context, h *http.Client, host string, key AppKey, r Repo, now time.Time) (Token, error) {
	base := githubAPIBase(host)
	if key.APIBase != "" && !strings.EqualFold(strings.TrimRight(key.APIBase, "/"), base) {
		return Token{}, ErrAppAPIBase
	}
	if key.Owner != "" && !strings.EqualFold(key.Owner, r.Owner) {
		return Token{}, ErrNoInstallation
	}
	app, err := appToken(key, now)
	if err != nil {
		return Token{}, err
	}
	c := githubHTTP(base, app, h)

	var installation struct {
		ID int64 `json:"id"`
	}
	err = c.getJSON(ctx, repoPath(r)+"/installation", nil, &installation)
	if errors.Is(err, ErrNotFound) {
		return Token{}, ErrNoInstallation
	}
	if err != nil {
		return Token{}, err
	}
	if installation.ID <= 0 {
		return Token{}, errAppAnswer
	}
	resp, err := c.do(ctx, http.MethodPost, "/app/installations/"+strconv.FormatInt(installation.ID, 10)+"/access_tokens",
		nil, map[string]any{"repositories": []string{r.Name}}, nil)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		// GitHub answers 422 for a repository that the installation does not have.
		return Token{}, ErrNoInstallation
	}
	if err != nil {
		return Token{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		Token string `json:"token"`
	}
	// The error of the decoder can hold a part of the answer.
	if err := decodeJSON(resp.Body, &answer); err != nil || answer.Token == "" {
		return Token{}, errAppAnswer
	}
	return NewToken([]byte(answer.Token)), nil
}

// appToken signs the token that proves the App to GitHub.
func appToken(key AppKey, now time.Time) (Token, error) {
	if !appIDPattern.MatchString(key.AppID) {
		return Token{}, ErrAppKey
	}
	private, ok := parseAppKey([]byte(key.PrivateKey.Reveal()))
	if !ok {
		return Token{}, ErrAppKey
	}
	claims, err := json.Marshal(map[string]any{
		"iss": key.AppID,
		"iat": now.Add(-appTokenBackdate).Unix(),
		"exp": now.Add(appTokenAhead).Unix(),
	})
	if err != nil {
		return Token{}, ErrAppKey
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	signature, err := rsa.SignPKCS1v15(rand.Reader, private, crypto.SHA256, sum[:])
	if err != nil {
		return Token{}, ErrAppKey
	}
	return NewToken([]byte(text + "." + base64.RawURLEncoding.EncodeToString(signature))), nil
}

func parseAppKey(text []byte) (*rsa.PrivateKey, bool) {
	block, _ := pem.Decode(text)
	if block == nil {
		return nil, false
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, true
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, false
	}
	key, ok := parsed.(*rsa.PrivateKey)
	return key, ok
}
