package provider

import "context"

// KeySource gives the keys of the providers that have no key file. An endpoint
// with KeyFromSource uses it.
type KeySource interface {
	Key(ctx context.Context, name string) (Key, error)
}

// KeyRefusal is a key that a KeySource did not give. Its text goes to the session,
// so Text holds no key and no text of another server. It matches ErrKeyUnavailable.
type KeyRefusal struct {
	Provider string
	Text     string
}

// Error returns the text for a person.
func (e *KeyRefusal) Error() string {
	return "Varroa cannot read the key of the provider " + e.Provider + ". " + e.Text
}

// Is reports whether target is ErrKeyUnavailable.
func (e *KeyRefusal) Is(target error) bool { return target == ErrKeyUnavailable }
