package oauthserver

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// commitDeadline bounds the publish of a rotation commit. A commit with no
// answer in this time has an unknown result, which a leader read settles.
const commitDeadline = 2 * time.Second

// replayInfo is the HKDF info string of the replay key.
const replayInfo = "varroa-oauth-replay"

// knownScopeWords is the order of the canonical scope.
var knownScopeWords = []string{"mcp:read", "mcp:write", "offline_access"}

// paramsHash is the hash p of the parameters of a refresh: the client ID,
// the scope words (the known words in their order, then each other word
// sorted), and the resources (each accepted form as the canonical resource,
// each once, sorted). It refuses nothing, so a changed parameter gives
// another hash.
func (s *Server) paramsHash(clientID, scope string, resources []string) string {
	have := map[string]bool{}
	var other []string
	for _, w := range strings.Fields(scope) {
		if have[w] {
			continue
		}
		have[w] = true
		if !slices.Contains(knownScopeWords, w) {
			other = append(other, w)
		}
	}
	words := make([]string, 0, len(have))
	for _, w := range knownScopeWords {
		if have[w] {
			words = append(words, w)
		}
	}
	slices.Sort(other)
	words = append(words, other...)
	// The count of resources separates an omitted resource from an empty one.
	seen := make(map[string]bool, len(resources))
	res := make([]string, 0, len(resources))
	for _, v := range resources {
		if cv, ok := CanonicalResource(v, s.canonical); ok {
			v = cv
		}
		if !seen[v] {
			seen[v] = true
			res = append(res, v)
		}
	}
	slices.Sort(res)
	sum := sha256.Sum256([]byte(clientID + "\n" + strings.Join(words, " ") + "\n" +
		strconv.Itoa(len(res)) + "\n" + strings.Join(res, "\n")))
	return hex.EncodeToString(sum[:])
}

// young reports whether a previous entry is inside the replay window. now
// is the clock of this replica; e.T is the clock of the committing replica.
func young(e store.PreviousEntry, now time.Time) bool {
	return now.Sub(e.T) < store.ReplayWindow
}

// replayAEAD derives the AES-256-GCM key of a replay record from the
// presented refresh token and the record salt.
func replayAEAD(t string, salt []byte) (cipher.AEAD, error) {
	k, err := hkdf.Key(sha256.New, []byte(t), salt, replayInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// seal encrypts the body of a refresh answer with a key from the presented
// token. Each seal uses a new salt and a new nonce.
func seal(t string, body []byte) (salt, nonce, ciphertext []byte, err error) {
	salt = make([]byte, 12)
	_, _ = rand.Read(salt)
	gcm, err := replayAEAD(t, salt)
	if err != nil {
		return nil, nil, nil, err
	}
	nonce = make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	return salt, nonce, gcm.Seal(nil, nonce, body, nil), nil
}

// open decrypts a replay record with a key from the presented token.
func open(t string, rec store.Replay) ([]byte, error) {
	gcm, err := replayAEAD(t, rec.Salt)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, rec.Nonce, rec.Ciphertext, nil)
}

// hash16 gives the first 16 bytes of the SHA-256 of a token.
func hash16(t string) []byte {
	sum := sha256.Sum256([]byte(t))
	return sum[:16]
}

// checkGrant runs step 1 of the refresh gate, before any write: it parses
// the token, reads the grant from the leader, and checks the grant, the
// client, and the owner. On a refusal it writes the answer and gives false.
func (s *Server) checkGrant(w http.ResponseWriter, r *http.Request, t string) (string, *store.GrantRecord, uint64, bool) {
	ctx := r.Context()
	id, ok := store.TokenGrantID("vmr_", t)
	if !ok {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return "", nil, 0, false
	}
	key, _ := store.GrantKey(id)
	rec, rev, err := s.st.ReadGrant(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return "", nil, 0, false
	}
	if err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return "", nil, 0, false
	}
	if rec.Grant.RevokedAt != 0 || !s.now().Before(rec.AbsoluteExpiresAt) ||
		r.PostForm.Get("client_id") != rec.Grant.ClientID {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return "", nil, 0, false
	}
	if _, err := ownerCheck(ctx, s.users, s.ns, rec); err != nil {
		if errors.Is(err, store.ErrOwnerGone) {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
		} else {
			oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		}
		return "", nil, 0, false
	}
	if strings.HasPrefix(rec.Grant.ClientID, "dcr_") {
		if _, _, err := s.st.Client(ctx, rec.Grant.ClientID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				oauthError(w, http.StatusBadRequest, "invalid_grant")
			} else {
				oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			}
			return "", nil, 0, false
		}
	}
	return key, rec, rev, true
}

// refreshGate runs a refresh: step 1 checks, step 2 classifies the token,
// step 3 runs the library, step 4 records the sealed answer, and step 5
// commits the rotation. No grant state changes before the commit, and the
// recorded tokens leave the BFF only after it.
func (s *Server) refreshGate(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
	ctx := r.Context()
	form := r.PostForm
	t := form.Get("refresh_token")
	p := s.paramsHash(form.Get("client_id"), form.Get("scope"), form["resource"])
	key, rec, rev, ok := s.checkGrant(w, r, t)
	if !ok {
		return
	}
	tx.Grant = rec
	tx.GrantKey = key
	tx.Revisions = map[string]uint64{key: rev}
	h16 := hash16(t)
	prev, err := store.UnpackPrevious(rec.Refresh.Previous)
	if err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if !bytes.Equal(h16, rec.Refresh.Current) {
		i := slices.IndexFunc(prev, func(e store.PreviousEntry) bool { return bytes.Equal(e.Hash, h16) })
		switch {
		case i >= 0 && young(prev[i], s.now()):
			s.replay(w, r, t, h16, p)
		case i >= 0:
			if rerr := s.st.Revoke(ctx, key, "reuse", ""); rerr != nil {
				s.log.Error("oauth refresh reuse could not revoke a grant", "grant", key, "error", rerr)
			}
			oauthError(w, http.StatusBadRequest, "invalid_grant")
		default:
			oauthError(w, http.StatusBadRequest, "invalid_grant")
		}
		return
	}

	canonicalForm(form, s.canonical)
	buf := newBufferedWriter()
	s.handler.ServeHTTP(buf, r)
	if tx.Fault {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if buf.status != http.StatusOK {
		buf.copyTo(w)
		return
	}
	if tx.Stage.RefreshCurrent == nil || tx.Stage.Access == nil {
		s.log.Error("oauth refresh without a staged rotation", "grant", key)
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	hNew16 := tx.Stage.RefreshCurrent
	salt, nonce, ciphertext, err := seal(t, buf.body.Bytes())
	if err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if err := s.st.CreateReplay(ctx, hex.EncodeToString(hNew16), store.Replay{
		GrantID:     rec.Grant.ID,
		ClientID:    rec.Grant.ClientID,
		P:           p,
		Status:      buf.status,
		ContentType: buf.header.Get("Content-Type"),
		Salt:        salt,
		Nonce:       nonce,
		Ciphertext:  ciphertext,
	}); err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}

	T := s.now()
	packed, err := store.PushPrevious(rec.Refresh.Previous, store.PreviousEntry{Hash: h16, T: T}, T)
	if err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	staged := *rec
	staged.Refresh.Current = hNew16
	staged.Refresh.Previous = packed
	staged.Grant.RefreshTokenExpiresAt = tx.Stage.RefreshExpiresAt
	store.AddAccessEntry(&staged, *tx.Stage.Access, T)
	outcome, lead, err := s.commit(ctx, key, rev, rec, &staged, commitDeadline)
	switch {
	case outcome == store.Committed:
		if strings.HasPrefix(rec.Grant.ClientID, "dcr_") {
			s.st.Touch(ctx, rec.Grant.ClientID, s.now())
		}
		buf.copyTo(w)
	case outcome == store.Conflict && lead != nil && lead.Grant.RevokedAt != 0:
		oauthError(w, http.StatusBadRequest, "invalid_grant")
	case outcome == store.Conflict && lead != nil && youngEntryOf(lead, h16, s.now()):
		s.replay(w, r, t, h16, p)
	default:
		if err != nil && !errors.Is(err, store.ErrConflict) {
			s.log.Warn("oauth refresh commit did not complete", "grant", key, "outcome", int(outcome), "error", err)
		}
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}

// youngEntryOf reports whether h16 is a young previous entry of rec.
func youngEntryOf(rec *store.GrantRecord, h16 []byte, now time.Time) bool {
	prev, err := store.UnpackPrevious(rec.Refresh.Previous)
	if err != nil {
		return false
	}
	i := slices.IndexFunc(prev, func(e store.PreviousEntry) bool { return bytes.Equal(e.Hash, h16) })
	return i >= 0 && young(prev[i], now)
}

// replay serves the committed answer of a replaced refresh token (step 6).
// It repeats the step 1 checks with a new leader read, and follows the hash
// chain of the grant: the record of the newest previous entry is named by
// refresh.current, the record of each older entry by the entry before it.
// A replay writes nothing to the store and touches no client.
func (s *Server) replay(w http.ResponseWriter, r *http.Request, t string, h16 []byte, p string) {
	_, rec, _, ok := s.checkGrant(w, r, t)
	if !ok {
		return
	}
	prev, err := store.UnpackPrevious(rec.Refresh.Previous)
	if err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	i := slices.IndexFunc(prev, func(e store.PreviousEntry) bool { return bytes.Equal(e.Hash, h16) })
	if i < 0 {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	next := rec.Refresh.Current
	if i > 0 {
		next = prev[i-1].Hash
	}
	rr, err := s.st.ReadReplay(r.Context(), hex.EncodeToString(next))
	if errors.Is(err, store.ErrNotFound) {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	if err != nil {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if rr.GrantID != rec.Grant.ID {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	if rr.P != p {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	body, err := open(t, rr)
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	if !young(prev[i], s.now()) {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	w.Header().Set("Content-Type", rr.ContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(rr.Status)
	_, _ = w.Write(body)
}
