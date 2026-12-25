package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// streamTokens is a secrets.TokenSource that asks the gateway on the command
// stream. The gateway sets the cell and the tenant.
type streamTokens struct{ agent *Agent }

var _ secrets.TokenSource = streamTokens{}

// Token returns a signed identity of by. The error is ErrNoAnswer when the stream
// is down or ends before the answer. Only such a request is safe to repeat.
func (s streamTokens) Token(ctx context.Context, by secrets.Subject, engine string) (secrets.Token, error) {
	a := s.agent
	id := a.identitySeq.Add(1)
	answer := a.identityWaiters.register(id)
	defer a.identityWaiters.cancel(id)

	msg := &mitev1.MiteMessage{Message: &mitev1.MiteMessage_IdentityRequest{IdentityRequest: &mitev1.IdentityRequest{
		RequestId:  &id,
		Purpose:    string(by.Purpose),
		Engine:     engine,
		ItemPath:   by.ItemPath,
		RunId:      by.RunID,
		Job:        by.Job,
		RefType:    by.RefType,
		Ref:        by.Ref,
		Fork:       by.Fork,
		Repository: by.Repository,
		Script:     by.Script,
	}}}
	// A send that flow control stalls holds sendMu, so the send has its own
	// goroutine. A read that ended sends nothing after the stall.
	failed := make(chan error, 1)
	go func() {
		a.sendMu.Lock()
		defer a.sendMu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if err := a.sendLocked(msg); err != nil {
			failed <- err
		}
	}()

	select {
	case <-ctx.Done():
		return secrets.Token{}, fmt.Errorf("%w: %w", identity.ErrUnavailable, ctx.Err())
	case <-failed:
		return secrets.Token{}, fmt.Errorf("%w: %w", identity.ErrUnavailable, identity.ErrNoAnswer)
	case reply := <-answer:
		return tokenOf(reply)
	}
}

// tokenOf reads one reply. A nil reply is the end of the stream.
func tokenOf(reply *mitev1.IdentityReply) (secrets.Token, error) {
	switch {
	case reply == nil:
		return secrets.Token{}, fmt.Errorf("%w: %w", identity.ErrUnavailable, identity.ErrNoAnswer)
	case reply.Reason == identity.ReasonRefused:
		return secrets.Token{}, identity.ErrRefused
	case reply.Reason != "" || reply.Token == "":
		return secrets.Token{}, identity.ErrUnavailable
	}
	return identity.NewToken(reply.Token, time.Unix(reply.ExpiresAtUnix, 0)), nil
}

// identityWaiterMap correlates an identity request with its reply. The read slots
// bound the number of waiters.
type identityWaiterMap struct {
	mu      sync.Mutex
	waiters map[uint64]chan *mitev1.IdentityReply
}

func newIdentityWaiterMap() *identityWaiterMap {
	return &identityWaiterMap{waiters: map[uint64]chan *mitev1.IdentityReply{}}
}

func (m *identityWaiterMap) register(id uint64) <-chan *mitev1.IdentityReply {
	ch := make(chan *mitev1.IdentityReply, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waiters[id] = ch
	return ch
}

func (m *identityWaiterMap) cancel(id uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.waiters, id)
}

// resolve gives reply to its waiter. It never blocks the receive loop. A reply
// that nobody waits for is dropped.
func (m *identityWaiterMap) resolve(reply *mitev1.IdentityReply) {
	if reply == nil || reply.RequestId == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ch, ok := m.waiters[*reply.RequestId]; ok {
		delete(m.waiters, *reply.RequestId)
		ch <- reply
	}
}

// releaseAll tells each waiter that the stream ended.
func (m *identityWaiterMap) releaseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, ch := range m.waiters {
		delete(m.waiters, id)
		ch <- nil
	}
}
