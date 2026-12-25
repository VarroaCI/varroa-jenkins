package secrets

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

type readerFunc func(ctx context.Context, by Subject, refs []Ref) ([]Secret, error)

func (f readerFunc) Read(ctx context.Context, by Subject, refs []Ref) ([]Secret, error) {
	return f(ctx, by, refs)
}

func logins(p *fakeProvider) int {
	n := 0
	for _, c := range p.seen() {
		if c == "login r" {
			n++
		}
	}
	return n
}

func TestNewProviderClearsCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before, after := &fakeProvider{}, &fakeProvider{}
		current := newTestReader(before)
		cache := NewCache(readerFunc(func(ctx context.Context, by Subject, refs []Ref) ([]Secret, error) {
			return current.Read(ctx, by, refs)
		}), time.Minute, time.Now)
		read := func() {
			t.Helper()
			if _, err := cache.Read(t.Context(), subject("payments"), []Ref{testRef("r", "a", "f")}); err != nil {
				t.Fatal(err)
			}
		}
		read()
		read()
		if logins(before) != 1 {
			t.Fatalf("a scan inside the time makes %d logins", logins(before))
		}
		current = newTestReader(after)
		cache.Clear()
		read()
		if logins(before) != 1 || logins(after) != 1 {
			t.Errorf("after the change: %d logins at the old address, %d at the new one", logins(before), logins(after))
		}

		// A read that started before the change does not fill the cache.
		hold := make(chan struct{})
		old := current
		current = readerFunc(func(ctx context.Context, by Subject, refs []Ref) ([]Secret, error) {
			<-hold
			return old.Read(ctx, by, refs)
		})
		cache.Clear()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = cache.Read(context.Background(), subject("payments"), []Ref{testRef("r", "a", "f")})
		}()
		synctest.Wait()
		cache.Clear()
		close(hold)
		<-done
		if len(cache.entries) != 0 {
			t.Error("an answer of the old settings is in the cache")
		}
	})
}

func TestCacheKeyHoldsTenant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeProvider{}
		cache := NewCache(newTestReader(p), time.Minute, time.Now)
		read := func(by Subject, refs ...Ref) {
			t.Helper()
			if _, err := cache.Read(t.Context(), by, refs); err != nil {
				t.Fatal(err)
			}
		}
		read(subject("payments"), testRef("r", "a", "f"))
		read(subject("billing"), testRef("r", "a", "f"))
		if logins(p) != 2 {
			t.Fatalf("two tenants make %d logins", logins(p))
		}
		read(subject("payments"), testRef("r", "a", "f"))
		read(subject("billing"), testRef("r", "a", "f"))
		if logins(p) != 2 {
			t.Fatalf("a second scan makes %d logins", logins(p))
		}
		other := subject("payments")
		other.Job = "build"
		read(other, testRef("r", "a", "f"))
		read(subject("payments"), testRef("r", "a", "g"))
		read(subject("payments"), testRef("r", "b", "f"))
		if logins(p) != 5 {
			t.Fatalf("another job, field, and path make %d logins", logins(p)-2)
		}
	})
}

func TestCacheEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeProvider{}
		cache := NewCache(newTestReader(p), time.Minute, time.Now)
		refs := []Ref{testRef("r", "a", "f")}
		out, err := cache.Read(t.Context(), subject("payments"), refs)
		if err != nil {
			t.Fatal(err)
		}
		delete(out[0].Fields, "f")
		time.Sleep(59 * time.Second)
		out, err = cache.Read(t.Context(), subject("payments"), refs)
		if err != nil || out[0].Fields["f"].Len() == 0 || logins(p) != 1 {
			t.Fatalf("after 59 seconds: %d logins, %v", logins(p), err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		cache.mu.Lock()
		left := len(cache.entries)
		cache.mu.Unlock()
		if left != 0 {
			t.Error("a value stays in memory after its time")
		}

		// A refusal is not in the cache.
		p.login = func(context.Context, string) error { return NewError(ReasonEngineLocked) }
		_, err = cache.Read(t.Context(), subject("payments"), refs)
		wantReason(t, err, ReasonEngineLocked)
		p.login = nil
		if _, err := cache.Read(t.Context(), subject("payments"), refs); err != nil {
			t.Errorf("after the refusal: %v", err)
		}
	})
}
