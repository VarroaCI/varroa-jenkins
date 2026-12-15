package api

import (
	"context"
	"sync"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// fakeOAuthAdmin is the only fake of OAuthAdmin. It holds the requests, their
// revisions, and the grants of each owner. Each write is at the revision of a
// read, as the store writes. A task that adds a method to OAuthAdmin adds it
// here and to *oauthserver.Server in the same task.
type fakeOAuthAdmin struct {
	mu       sync.Mutex
	requests map[string]store.RequestView
	revs     map[string]uint64
	grants   map[string][]store.GrantRecord

	// readErr, writeErr, and listErr answer each read, write, and grant list.
	readErr, writeErr, listErr error
	// beforeWrite runs one time at the start of the next bind or decision,
	// before the revision check. A test writes there to make the write lose.
	beforeWrite func()

	binds, decisions int
}

func newFakeOAuthAdmin() *fakeOAuthAdmin {
	return &fakeOAuthAdmin{
		requests: map[string]store.RequestView{},
		revs:     map[string]uint64{},
		grants:   map[string][]store.GrantRecord{},
	}
}

// put stores a request at a new revision.
func (f *fakeOAuthAdmin) put(v store.RequestView) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests[v.ID] = v
	f.revs[v.ID]++
}

// request answers the stored request id.
func (f *fakeOAuthAdmin) request(id string) store.RequestView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[id]
}

// remove deletes the request id, as the bucket TTL does.
func (f *fakeOAuthAdmin) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.requests, id)
	delete(f.revs, id)
}

func (f *fakeOAuthAdmin) GetRequest(_ context.Context, id string) (store.RequestView, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return store.RequestView{}, 0, f.readErr
	}
	v, ok := f.requests[id]
	if !ok {
		return store.RequestView{}, 0, store.ErrNotFound
	}
	return v, f.revs[id], nil
}

// write runs the hook, checks the revision, and changes the request.
func (f *fakeOAuthAdmin) write(id string, rev uint64, change func(*store.VarroaRequest)) (uint64, error) {
	f.mu.Lock()
	hook := f.beforeWrite
	f.beforeWrite = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	v, ok := f.requests[id]
	if !ok {
		return 0, store.ErrNotFound
	}
	if rev == 0 || f.revs[id] != rev {
		return 0, store.ErrConflict
	}
	change(&v.Varroa)
	f.requests[id] = v
	f.revs[id]++
	return f.revs[id], nil
}

func (f *fakeOAuthAdmin) BindRequest(_ context.Context, id, owner string, rev uint64) (uint64, error) {
	newRev, err := f.write(id, rev, func(v *store.VarroaRequest) { v.BoundTo = owner })
	if err == nil {
		f.mu.Lock()
		f.binds++
		f.mu.Unlock()
	}
	return newRev, err
}

func (f *fakeOAuthAdmin) Decide(_ context.Context, id string, d store.Decision, rev uint64) error {
	_, err := f.write(id, rev, func(v *store.VarroaRequest) {
		v.State = d.Decision
		v.Decision = d.Decision
		v.Scope = d.Scope
		v.DecidedAt = d.DecidedAt
		v.Decider = d.Decider
	})
	if err == nil {
		f.mu.Lock()
		f.decisions++
		f.mu.Unlock()
	}
	return err
}

func (f *fakeOAuthAdmin) ListGrantsByOwner(_ context.Context, owner string) ([]store.GrantRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]store.GrantRecord(nil), f.grants[owner]...), nil
}
