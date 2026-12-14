package apikey

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

const (
	defaultTTL    = 60 * time.Second
	maxRetries    = 3
	flushInterval = time.Minute
)

// keyStore defines the storage operations needed by the Verifier.
type keyStore interface {
	GetSecret(ctx context.Context, name, namespace string) (map[string][]byte, error)
	// CreateSecretExclusive must surface an AlreadyExists error (not swallow it)
	// so Generate can detect a prefix collision and retry with a fresh prefix.
	CreateSecretExclusive(ctx context.Context, name, namespace string, labels map[string]string, data map[string][]byte) error
	// PatchSecretData updates only the given data keys, preserving labels.
	PatchSecretData(ctx context.Context, name, namespace string, data map[string][]byte) error
	DeleteSecret(ctx context.Context, name, namespace string) error
	ListSecrets(ctx context.Context, namespace, labelSelector string) ([]map[string][]byte, error)
	ListGroupCRDs(ctx context.Context) ([]*v1alpha1.Group, error)
	GetUserCRD(ctx context.Context, name, namespace string) (*v1alpha1.User, error)
}

// Verifier validates API key tokens and produces *auth.Claims.
type Verifier struct {
	store    keyStore
	ns       string
	cache    *verifiedCache
	lastSeen *lastUsedTracker
}

// NewVerifier creates a new API key Verifier.
func NewVerifier(store keyStore, ns string) *Verifier {
	v := &Verifier{
		store:    store,
		ns:       ns,
		cache:    newVerifiedCache(defaultTTL),
		lastSeen: newLastUsedTracker(),
	}
	go v.lastSeen.runFlushLoop(flushInterval, v.flushLastUsed)
	return v
}

// ownerKindLDAP is the ownerKind value of a key that an ldap session made.
// The owner of such a key is a directory account with no User object, so the
// key reads no User object and holds no group.
const ownerKindLDAP = "ldap"

// Generate creates a new API key for the specified identity and returns the raw token.
// userRef names the User object of the owner. The key stores the name and the
// UID of that object, and each check compares them. A missing object answers
// ErrNoOwner. When name is non-empty, it is stored as the key's display name
// in the secret data.
func (v *Verifier) Generate(ctx context.Context, claims *auth.Claims, expiresIn time.Duration, userRef string, name string) (prefix, secret, token string, err error) {
	user, err := v.newKeyOwner(ctx, claims, userRef)
	if err != nil {
		return "", "", "", err
	}
	return v.generate(ctx, claims, expiresIn, name, map[string][]byte{
		"userRef": []byte(userRef),
		"userUID": []byte(user.UID),
	})
}

// GenerateLDAPKey creates an ldap key with the identity of claims. The key
// stores ownerKind "ldap" and no owner object. Each check answers its stored
// identity with no group. Only the BFF calls it in ldap mode, for a verified
// ldap session or an ldap key of the caller.
func (v *Verifier) GenerateLDAPKey(ctx context.Context, claims *auth.Claims, expiresIn time.Duration, name string) (prefix, secret, token string, err error) {
	return v.generate(ctx, claims, expiresIn, name, map[string][]byte{
		"ownerKind": []byte(ownerKindLDAP),
	})
}

// generate stores a new key with the owner fields that the caller selects.
func (v *Verifier) generate(ctx context.Context, claims *auth.Claims, expiresIn time.Duration, name string, ownerFields map[string][]byte) (prefix, secret, token string, err error) {
	for range maxRetries {
		prefix, secret, token, err = Generate()
		if err != nil {
			return "", "", "", fmt.Errorf("generate token: %w", err)
		}

		owner := claims.PreferredUsername
		if owner == "" {
			owner = claims.Subject
		}
		labels := map[string]string{
			"varroa.dev/apikey":      "true",
			"varroa.dev/apikey-user": ownerLabel(owner),
		}

		data := map[string][]byte{
			"hash":              []byte(Hash(secret)),
			"subject":           []byte(claims.Subject),
			"email":             []byte(claims.Email),
			"name":              []byte(claims.Name),
			"preferredUsername": []byte(claims.PreferredUsername),
			"created":           []byte(time.Now().Format(time.RFC3339)),
		}
		for k, val := range ownerFields {
			data[k] = val
		}
		if name != "" {
			data["keyName"] = []byte(name)
		}
		if expiresIn > 0 {
			data["expires"] = []byte(time.Now().Add(expiresIn).Format(time.RFC3339))
		}
		// lastUsed is intentionally not set at creation — a never-used key reports
		// an empty lastUsed (the throttled flush populates it on first use).

		err = v.store.CreateSecretExclusive(ctx, "apikey-"+prefix, v.ns, labels, data)
		if err == nil {
			return prefix, secret, token, nil
		}
		// Only a prefix collision is retryable; any other error is fatal.
		if !apierrors.IsAlreadyExists(err) {
			return "", "", "", fmt.Errorf("create key: %w", err)
		}
		// Collision — regenerate prefix and retry.
	}
	return "", "", "", fmt.Errorf("create key: max retries exceeded after prefix collisions")
}

// Verify validates a vk_ token and returns the owning user's claims.
func (v *Verifier) Verify(ctx context.Context, rawToken string) (*auth.Claims, error) {
	prefix, secret, err := Parse(rawToken)
	if err != nil {
		return nil, err
	}

	// Check cache.
	if cached := v.cache.get(prefix, secret); cached != nil {
		return cached, nil
	}

	gen := v.cache.generation()
	k, err := v.verifyUncached(ctx, prefix, secret)
	if err != nil {
		return nil, err
	}

	if auth.ReservedSubject(k.claims) {
		return nil, fmt.Errorf("key identity: %w", auth.ErrReservedSubject)
	}
	v.cache.set(prefix, k.storedHash, k.claims, k.ownerUID, gen, k.expires)
	v.lastSeen.record(prefix)
	return k.claims, nil
}

// VerifyFresh performs full verification without reading or writing the
// verified cache. It always fetches the Secret and checks the hash/expiry.
// Unlike Verify, it does not consult v.cache at all.
func (v *Verifier) VerifyFresh(ctx context.Context, rawToken string) (*auth.Claims, error) {
	prefix, secret, err := Parse(rawToken)
	if err != nil {
		return nil, err
	}

	k, err := v.verifyUncached(ctx, prefix, secret)
	if err != nil {
		return nil, err
	}

	v.lastSeen.record(prefix)
	return k.claims, nil
}

// verifiedKey is the result of one store read of a key.
type verifiedKey struct {
	claims     *auth.Claims
	storedHash string
	// ownerUID is the UID of the owner User object. An ldap key has none.
	ownerUID string
	// expires is the expiry of the key. A key without an expiry holds zero.
	expires time.Time
}

// verifyUncached performs the full verification logic without reading or
// writing the verified cache.
func (v *Verifier) verifyUncached(ctx context.Context, prefix, secret string) (*verifiedKey, error) {
	data, exp, err := v.readKey(ctx, prefix, secret)
	if err != nil {
		return nil, err
	}
	return v.keyFromData(ctx, prefix, data, exp)
}

// keyFromData resolves the owner and the groups of a key that the store read
// answered.
func (v *Verifier) keyFromData(ctx context.Context, prefix string, data map[string][]byte, exp time.Time) (*verifiedKey, error) {
	// Resolve the owner and its group memberships. An ldap key reads no
	// User object, so it never gets the groups of an account.
	var groups []string
	var ownerUID string
	switch kind := string(data["ownerKind"]); kind {
	case "":
		owner, err := keyOwner(ctx, v.store, v.ns, data)
		if err != nil {
			return nil, fmt.Errorf("resolve owner: %w", err)
		}
		groups, err = ownerGroups(ctx, v.store, owner, data)
		if err != nil {
			return nil, fmt.Errorf("resolve groups: %w", err)
		}
		ownerUID = string(owner.UID)
	case ownerKindLDAP:
		groups = []string{}
	default:
		return nil, fmt.Errorf("%w: unknown owner kind %q", ErrNoOwner, kind)
	}

	claims := &auth.Claims{
		Subject:           string(data["subject"]),
		Email:             string(data["email"]),
		Name:              string(data["name"]),
		PreferredUsername: string(data["preferredUsername"]),
		Groups:            groups,
		APIKeyPrefix:      prefix,
	}
	return &verifiedKey{claims, string(data["hash"]), ownerUID, exp}, nil
}

// getKey reads the Secret of a key. A store error other than NotFound
// wraps ErrUnavailable.
func (v *Verifier) getKey(ctx context.Context, prefix string) (map[string][]byte, error) {
	data, err := v.store.GetSecret(ctx, "apikey-"+prefix, v.ns)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: get key: %v", ErrUnavailable, err)
		}
		return nil, fmt.Errorf("get key: %w", err)
	}
	return data, nil
}

// keyExpiry answers the expiry of a key. A key without an expiry answers zero.
// Fail closed: an unparseable expires field rejects the key rather than
// treating it as never-expiring.
func keyExpiry(data map[string][]byte) (time.Time, error) {
	expRaw := string(data["expires"])
	if expRaw == "" {
		return time.Time{}, nil
	}
	exp, err := time.Parse(time.RFC3339, expRaw)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid expiry on key")
	}
	if time.Now().After(exp) {
		return time.Time{}, fmt.Errorf("key expired")
	}
	return exp, nil
}

// readKey reads the Secret of a key and checks the secret and the expiry. It
// answers the Secret data and the expiry of the key.
func (v *Verifier) readKey(ctx context.Context, prefix, secret string) (map[string][]byte, time.Time, error) {
	data, err := v.getKey(ctx, prefix)
	if err != nil {
		return nil, time.Time{}, err
	}
	if !Verify(secret, string(data["hash"])) {
		return nil, time.Time{}, fmt.Errorf("invalid secret")
	}
	exp, err := keyExpiry(data)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, exp, nil
}

// CheckKey reads the key with prefix again for an open event stream. It
// answers the present claims of the key, or an error when the key is gone,
// expired, has no owner, or holds a reserved identity. It proves no secret,
// so the caller must hold a prefix that a verify accepted. A live cache entry
// answers without a store read, so the store sees at most one read of a key
// in each cache life on each replica. A store error wraps
// auth.ErrCheckUnavailable.
func (v *Verifier) CheckKey(ctx context.Context, prefix string) (*auth.Claims, error) {
	if cached := v.cache.peek(prefix); cached != nil {
		return cached, nil
	}
	gen := v.cache.generation()
	k, err := v.checkUncached(ctx, prefix)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			return nil, fmt.Errorf("%w: %w", auth.ErrCheckUnavailable, err)
		}
		return nil, err
	}
	v.cache.set(prefix, k.storedHash, k.claims, k.ownerUID, gen, k.expires)
	return k.claims, nil
}

// checkUncached reads a key by prefix without the secret check.
func (v *Verifier) checkUncached(ctx context.Context, prefix string) (*verifiedKey, error) {
	data, err := v.getKey(ctx, prefix)
	if err != nil {
		return nil, err
	}
	exp, err := keyExpiry(data)
	if err != nil {
		return nil, err
	}
	k, err := v.keyFromData(ctx, prefix, data, exp)
	if err != nil {
		return nil, err
	}
	if auth.ReservedSubject(k.claims) {
		return nil, fmt.Errorf("key identity: %w", auth.ErrReservedSubject)
	}
	return k, nil
}

// LDAPKeyClaims checks rawToken without the cache. For an ldap key it answers
// the stored identity with no group and true. For a valid key of another kind
// it answers false. A missing, revoked, expired, or wrong key answers an error.
func (v *Verifier) LDAPKeyClaims(ctx context.Context, rawToken string) (*auth.Claims, bool, error) {
	prefix, secret, err := Parse(rawToken)
	if err != nil {
		return nil, false, err
	}
	data, _, err := v.readKey(ctx, prefix, secret)
	if err != nil {
		return nil, false, err
	}
	if string(data["ownerKind"]) != ownerKindLDAP {
		return nil, false, nil
	}
	return &auth.Claims{
		Subject:           string(data["subject"]),
		Email:             string(data["email"]),
		Name:              string(data["name"]),
		PreferredUsername: string(data["preferredUsername"]),
		Groups:            []string{},
	}, true, nil
}

// maxLabelValue is the Kubernetes limit on a label value.
const maxLabelValue = 63

// ownerLabel returns the varroa.dev/apikey-user label value for a key
// owner. A label value cannot hold ":", so a local account beside OIDC
// ("local:<name>") is labeled "local.<name>". A value longer than 63
// characters is cut and ends with a short hash of the owner. ListByUser
// compares the stored owner, so two owners that share a label stay apart.
func ownerLabel(owner string) string {
	label := owner
	if name, ok := strings.CutPrefix(owner, auth.LocalSubjectPrefix); ok {
		label = "local." + name
	}
	if len(label) <= maxLabelValue {
		return label
	}
	sum := sha256.Sum256([]byte(owner))
	return label[:maxLabelValue-9] + "." + hex.EncodeToString(sum[:4])
}

// ListByUser returns metadata for all API keys owned by the given user. The
// label only narrows the list: a key counts only when its stored owner
// equals user, so two owners that share a label value never see each
// other's keys.
func (v *Verifier) ListByUser(ctx context.Context, user string) ([]KeyMeta, error) {
	all, err := v.store.ListSecrets(ctx, v.ns, "varroa.dev/apikey-user="+ownerLabel(user))
	if err != nil {
		return nil, err
	}
	var out []KeyMeta
	for _, data := range all {
		owner := string(data["preferredUsername"])
		if owner == "" {
			owner = string(data["subject"])
		}
		if owner != user {
			continue
		}
		out = append(out, keyMetaFromData(data))
	}
	return out, nil
}

// ListAll returns metadata for all API keys (admin view).
func (v *Verifier) ListAll(ctx context.Context) ([]KeyMeta, error) {
	all, err := v.store.ListSecrets(ctx, v.ns, "varroa.dev/apikey=true")
	if err != nil {
		return nil, err
	}
	var out []KeyMeta
	for _, data := range all {
		out = append(out, keyMetaFromData(data))
	}
	return out, nil
}

// Revoke deletes an API key and evicts it from the cache. The evict runs after
// the delete, so a verify that read the key before the delete stores no entry.
func (v *Verifier) Revoke(ctx context.Context, prefix string) error {
	err := v.store.DeleteSecret(ctx, "apikey-"+prefix, v.ns)
	v.cache.evict(prefix)
	v.lastSeen.forget(prefix)
	return err
}

// RevokeUserKeys evicts every cache entry of the User object from this
// verifier and deletes every key that the object owns. It answers the number
// of keys that it deleted. A nil verifier deletes nothing.
func (v *Verifier) RevokeUserKeys(ctx context.Context, user *v1alpha1.User) (int, error) {
	if v == nil || user == nil {
		return 0, nil
	}
	v.cache.evictOwner(string(user.UID))
	all, err := v.store.ListSecrets(ctx, v.ns, "varroa.dev/apikey=true")
	if err != nil {
		return 0, fmt.Errorf("list keys: %w", err)
	}
	revoked := 0
	for _, data := range all {
		prefix, ok := strings.CutPrefix(string(data["_name"]), "apikey-")
		if !ok || prefix == "" || !ownedBy(data, user) {
			continue
		}
		if err := v.Revoke(ctx, prefix); err != nil {
			return revoked, fmt.Errorf("revoke key %s: %w", prefix, err)
		}
		revoked++
	}
	return revoked, nil
}

// userDeleteTimeout bounds the key revoke that one User delete event starts.
const userDeleteTimeout = 30 * time.Second

// UserDeleteHandler answers an informer handler that revokes the keys of each
// deleted User object. The informer must hold *v1alpha1.User objects. Each
// BFF replica that runs the handler evicts the keys from its own cache, so a
// delete through any path refuses the keys on every replica at once.
func (v *Verifier) UserDeleteHandler(logger *slog.Logger) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{DeleteFunc: func(obj any) {
		if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = tombstone.Obj
		}
		user, ok := obj.(*v1alpha1.User)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), userDeleteTimeout)
		defer cancel()
		n, err := v.RevokeUserKeys(ctx, user)
		if err != nil {
			logger.Warn("revoke the API keys of a deleted user", "user", user.Name, "error", err)
			return
		}
		if n > 0 {
			logger.Info("revoked the API keys of a deleted user", "user", user.Name, "keys", n)
		}
	}}
}

// ownedBy reports whether a key belongs to the User object. A key with an
// ownerKind, such as an ldap key, belongs to no User object. A key with a UID
// matches on the UID alone. A key without a UID matches on each name that
// its owner check reads.
func ownedBy(data map[string][]byte, user *v1alpha1.User) bool {
	if string(data["ownerKind"]) != "" {
		return false
	}
	if uid := string(data["userUID"]); uid != "" {
		return uid == string(user.UID)
	}
	return slices.Contains(ownerNames(data), user.Name)
}

// Rotate issues a new key and deletes the old one. On partial failure (new
// created but old delete fails), returns a RotateError carrying the new token.
// When name is empty, the old key's keyName is carried forward.
func (v *Verifier) Rotate(ctx context.Context, claims *auth.Claims, oldPrefix string, expiresIn time.Duration, userRef string, name string) (newPrefix, newSecret, newToken string, err error) {
	return v.rotate(ctx, oldPrefix, name, func(name string) (string, string, string, error) {
		return v.Generate(ctx, claims, expiresIn, userRef, name)
	})
}

// RotateLDAPKey is Rotate for an ldap session: the new key is an ldap key.
func (v *Verifier) RotateLDAPKey(ctx context.Context, claims *auth.Claims, oldPrefix string, expiresIn time.Duration, name string) (newPrefix, newSecret, newToken string, err error) {
	return v.rotate(ctx, oldPrefix, name, func(name string) (string, string, string, error) {
		return v.GenerateLDAPKey(ctx, claims, expiresIn, name)
	})
}

// rotate makes the new key through gen and then deletes the old key.
func (v *Verifier) rotate(ctx context.Context, oldPrefix, name string, gen func(name string) (string, string, string, error)) (newPrefix, newSecret, newToken string, err error) {
	// Carry forward old keyName when caller doesn't supply a new name.
	if name == "" {
		if data, getErr := v.store.GetSecret(ctx, "apikey-"+oldPrefix, v.ns); getErr == nil {
			if oldName := string(data["keyName"]); oldName != "" {
				name = oldName
			}
		}
	}
	newPrefix, newSecret, newToken, err = gen(name)
	if err != nil {
		return "", "", "", fmt.Errorf("rotate: generate new key: %w", err)
	}

	delErr := v.store.DeleteSecret(ctx, "apikey-"+oldPrefix, v.ns)
	// Evict the old prefix after the delete, whatever its result.
	v.cache.evict(oldPrefix)
	v.lastSeen.forget(oldPrefix)

	if delErr != nil {
		return newPrefix, newSecret, newToken, &RotateError{
			NewToken: newToken,
			Err:      fmt.Errorf("delete old key: %w", delErr),
		}
	}
	return newPrefix, newSecret, newToken, nil
}

func (v *Verifier) flushLastUsed(prefix string, lastUsed time.Time) {
	ctx := context.Background()
	name := "apikey-" + prefix
	// Patch only the lastUsed field. A full create-or-update would replace the
	// object and drop the key's labels, making it invisible to list endpoints.
	_ = v.store.PatchSecretData(ctx, name, v.ns, map[string][]byte{
		"lastUsed": []byte(lastUsed.Format(time.RFC3339)),
	})
}

// newKeyOwner reads the User object that a new key binds to. A local session
// names the UID of its User object, and the object must still carry it, so a
// session of an earlier account with the same name gets no key.
func (v *Verifier) newKeyOwner(ctx context.Context, claims *auth.Claims, userRef string) (*v1alpha1.User, error) {
	if userRef == "" {
		return nil, ErrNoOwner
	}
	u, err := v.store.GetUserCRD(ctx, userRef, v.ns)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrNoOwner, userRef)
		}
		return nil, fmt.Errorf("%w: get user CRD: %v", ErrUnavailable, err)
	}
	if u == nil || u.UID == "" {
		return nil, fmt.Errorf("%w: %s", ErrNoOwner, userRef)
	}
	if claims != nil && claims.UserUID != "" && claims.UserUID != string(u.UID) {
		return nil, fmt.Errorf("%w: %s has another UID", ErrNoOwner, userRef)
	}
	return u, nil
}

// keyIdentity answers the name that the stored claims of a key give the
// owner: the preferred username, else the subject.
func keyIdentity(data map[string][]byte) string {
	if pu := string(data["preferredUsername"]); pu != "" {
		return pu
	}
	return string(data["subject"])
}

// ownerNames answers the User object names that the owner check reads, in
// order. A key with userRef names one object. Only a key made before userRef
// existed reads the stored identity and then the oidc- name of the subject.
func ownerNames(data map[string][]byte) []string {
	if userRef := string(data["userRef"]); userRef != "" {
		return []string{userRef}
	}
	var names []string
	if id := keyIdentity(data); id != "" {
		names = append(names, id)
	}
	if subject := string(data["subject"]); subject != "" {
		h := sha256.Sum256([]byte(subject))
		names = append(names, "oidc-"+hex.EncodeToString(h[:])[:32])
	}
	return names
}

// keyOwner answers the User object that owns a key. A key that holds a UID
// accepts only the object with that UID. A key without a UID reads the names
// of ownerNames in order and accepts the first object that is not newer than
// the key. It skips a newer object, because that object is a later account
// with a stored name. Any other answer is ErrNoOwner. A store error other
// than NotFound answers ErrUnavailable.
func keyOwner(ctx context.Context, store keyStore, ns string, data map[string][]byte) (*v1alpha1.User, error) {
	uid := string(data["userUID"])
	var created time.Time
	if uid == "" {
		c, err := time.Parse(time.RFC3339, string(data["created"]))
		if err != nil {
			return nil, fmt.Errorf("%w: the key has no creation time", ErrNoOwner)
		}
		created = c
	}
	for _, name := range ownerNames(data) {
		u, err := store.GetUserCRD(ctx, name, ns)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("%w: get user CRD: %v", ErrUnavailable, err)
		}
		if u == nil {
			continue
		}
		if uid != "" {
			if string(u.UID) != uid {
				return nil, fmt.Errorf("%w: %s has another UID", ErrNoOwner, u.Name)
			}
			return u, nil
		}
		if u.CreationTimestamp.After(created) {
			continue
		}
		return u, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrNoOwner, keyIdentity(data))
}

// ownerGroups answers the groups of the owner User object of a key:
//   - managed-by=local → the Group objects that list the owner as a member
//   - any other managed-by → User.Status.ObservedGroups
func ownerGroups(ctx context.Context, store keyStore, user *v1alpha1.User, data map[string][]byte) ([]string, error) {
	resolveFor := keyIdentity(data)

	managedBy := user.Labels[v1alpha1.LabelManagedBy]
	if managedBy == v1alpha1.ManagedByLocal {
		// Scan Group CRD members for preferredUsername-or-subject (the same
		// identity the login path matches on — see auth/local resolveGroups).
		// A local account beside OIDC carries "local:<name>"; group members
		// name the bare username.
		memberName := strings.TrimPrefix(resolveFor, auth.LocalSubjectPrefix)
		all, err := store.ListGroupCRDs(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: list groups: %v", ErrUnavailable, err)
		}
		var groups []string
		for _, g := range all {
			for _, m := range g.Spec.Members {
				if m == memberName {
					groups = append(groups, g.Name)
					break
				}
			}
		}
		if groups == nil {
			groups = []string{}
		}
		return groups, nil
	}

	// IdP-managed (or any other non-local) → return ObservedGroups verbatim.
	groups := user.Status.ObservedGroups
	if groups == nil {
		groups = []string{}
	}
	return groups, nil
}

// KeyMeta is the non-secret metadata returned by list endpoints.
type KeyMeta struct {
	Prefix   string `json:"prefix"`
	Created  string `json:"created"`
	LastUsed string `json:"lastUsed,omitempty"`
	Expires  string `json:"expires,omitempty"`
	Name     string `json:"name,omitempty"`
}

func keyMetaFromData(data map[string][]byte) KeyMeta {
	prefix := ""
	if name := string(data["_name"]); len(name) > 7 {
		prefix = name[7:] // strip "apikey-" prefix
	}
	return KeyMeta{
		Prefix:   prefix,
		Created:  string(data["created"]),
		LastUsed: string(data["lastUsed"]),
		Expires:  string(data["expires"]),
		Name:     string(data["keyName"]),
	}
}
