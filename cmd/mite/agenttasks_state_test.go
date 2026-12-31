package main

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// taskMite is a real mite process with its loopback listener. Its gateway answers
// each cross-tenant request with taskReply.
type taskMite struct {
	*Agent
	port int

	mu   sync.Mutex
	sent []*mitev1.MiteMessage
}

const taskReply = `{"kind":"task_start","task":{"admission":"pending"}}`

func newTaskMite(t *testing.T) *taskMite {
	t.Helper()
	return newTaskMiteIn(t, t.TempDir())
}

// newTaskMiteIn starts a mite process whose state directory is dir.
func newTaskMiteIn(t *testing.T, dir string) *taskMite {
	t.Helper()
	m := &taskMite{Agent: mustNewAgent(t, Config{})}
	m.Logger = slog.New(slog.DiscardHandler)
	m.miteDir = dir
	m.loopbackTokenDir = t.TempDir()
	m.loopbackPort = 0
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := m.startLoopback(ctx); err != nil {
		t.Fatal(err)
	}
	m.port = tcpPort(t, m.loopbackListener)
	return m
}

// toMiteMessage is one message of the gateway. The stream closes handled, when it is
// set, after the mite handled the message.
type toMiteMessage struct {
	msg     *mitev1.OperatorMessage
	handled chan struct{}
}

// connect opens one stream. send gives the mite one message and returns after the
// mite handled it. end closes the stream and waits for the end of the receive loop.
func (m *taskMite) connect(t *testing.T) (send func(*mitev1.OperatorMessage), end func()) {
	t.Helper()
	ch := make(chan toMiteMessage, 16)
	// The receive loop asks for a message only after it handled the last one, and it
	// asks one at a time. So handled needs no lock.
	var handled chan struct{}
	setTestStream(m.Agent, &concurrentSendStream{
		sendFn: func(msg *mitev1.MiteMessage) error {
			m.mu.Lock()
			m.sent = append(m.sent, msg)
			m.mu.Unlock()
			if req := msg.GetCrossTenantRequest(); req != nil {
				ch <- toMiteMessage{msg: &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_CrossTenantResponse{
					CrossTenantResponse: &mitev1.CrossTenantResponse{RequestId: req.RequestId, Kind: req.Kind, PayloadJson: taskReply}}}}
			}
			return nil
		},
		recvFn: func() (*mitev1.OperatorMessage, error) {
			if handled != nil {
				close(handled)
			}
			next, ok := <-ch
			handled = next.handled
			if !ok {
				return nil, io.EOF
			}
			return next.msg, nil
		},
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.processCommands(context.Background())
	}()
	send = func(msg *mitev1.OperatorMessage) {
		t.Helper()
		next := toMiteMessage{msg: msg, handled: make(chan struct{})}
		ch <- next
		await(t, next.handled, "the mite did not handle the message")
	}
	end = sync.OnceFunc(func() {
		close(ch)
		await(t, done, "the receive loop did not end")
	})
	t.Cleanup(end)
	return send, end
}

// await waits for the close of done. The timeout is only a watchdog.
func await(t *testing.T, done <-chan struct{}, text string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(secretsTestWait):
		t.Fatal(text)
	}
}

// messages answers what the mite sent to the gateway.
func (m *taskMite) messages() []*mitev1.MiteMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*mitev1.MiteMessage(nil), m.sent...)
}

func taskStateMessage(on bool) *mitev1.OperatorMessage {
	return &mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_AgentTasksState{AgentTasksState: &mitev1.AgentTasksState{Enabled: on}}}
}

func (m *taskMite) wantState(t *testing.T, step string, want agentTasksState) {
	t.Helper()
	if got := m.agentTasksState(); got != want {
		t.Fatalf("%s: the state is %s, want %s", step, got, want)
	}
}

// wantStart posts a task_start and tests the status of the answer.
func (m *taskMite) wantStart(t *testing.T, step string, want int) {
	t.Helper()
	if got, body := m.post(t, "/v1/cross-tenant/task/start", m.loopbackToken, `{"kind":"task_start"}`); got != want {
		t.Fatalf("%s: a task_start gives %d (%s), want %d", step, got, body, want)
	}
}

func TestAgentTasksState(t *testing.T) {
	t.Run("A new process waits for its state", func(t *testing.T) {
		m := newTaskMite(t)
		send, end := m.connect(t)
		m.wantState(t, "a new process", agentTasksUnknown)
		m.wantStart(t, "before the message", http.StatusServiceUnavailable)
		send(taskStateMessage(true))
		m.wantState(t, "after the message", agentTasksOn)
		m.wantStart(t, "after the message", http.StatusOK)

		// A new stream of the same process keeps the last value until its message.
		end()
		m.wantState(t, "the end of the stream", agentTasksOn)
		send, _ = m.connect(t)
		m.wantStart(t, "a new stream", http.StatusOK)
		send(taskStateMessage(false))
		m.wantState(t, "after the turn-off", agentTasksOff)
		m.wantStart(t, "after the turn-off", http.StatusNotFound)
	})

	t.Run("A state from before a restart is not used", func(t *testing.T) {
		before := newTaskMite(t)
		send, end := before.connect(t)
		send(taskStateMessage(true))
		before.wantState(t, "before the restart", agentTasksOn)
		end()

		// The new process has the directory of the last one from its start.
		after := newTaskMiteIn(t, before.miteDir)
		after.connect(t)
		after.wantState(t, "after the restart", agentTasksUnknown)
		after.wantStart(t, "after the restart", http.StatusServiceUnavailable)
	})

	t.Run("An older operator opens no route", func(t *testing.T) {
		m := newTaskMite(t)
		send, _ := m.connect(t)
		// An older operator sends each other message. A message of a later operator has
		// no field that this mite knows.
		send(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_ContentHeld{ContentHeld: &mitev1.ContentHeld{}}})
		send(&mitev1.OperatorMessage{})
		send(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_TokenGrant{
			TokenGrant: &mitev1.TokenGrant{MiteJenkinsToken: "t", MiteJenkinsTokenExp: 1}}})
		if m.currentJenkinsToken() == "" {
			t.Fatal("the mite did not read the messages")
		}
		m.wantState(t, "an older operator", agentTasksUnknown)
		m.wantStart(t, "an older operator", http.StatusServiceUnavailable)
		if sent := m.messages(); len(sent) != 0 {
			t.Errorf("the mite sent %d messages, want none", len(sent))
		}
	})

	t.Run("A change of the state writes nothing to Jenkins", func(t *testing.T) {
		var calls atomic.Int32
		jenkins := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer jenkins.Close()
		m := newTaskMite(t)
		m.localJenkinsURL, m.cfg.JenkinsURL = jenkins.URL, jenkins.URL
		m.writeMarker(appliedMarker{composite: "converged"})
		before := dirContent(t, m.miteDir)
		if len(before) == 0 {
			t.Fatal("the mite wrote no marker")
		}
		send, end := m.connect(t)
		for _, on := range []bool{true, false} {
			send(taskStateMessage(on))
		}
		m.wantState(t, "after the two messages", agentTasksOff)
		end()
		if after := dirContent(t, m.miteDir); !maps.Equal(before, after) {
			t.Errorf("the files of the mite changed from %v to %v", before, after)
		}
		if n := calls.Load(); n != 0 {
			t.Errorf("%d calls to Jenkins, want none", n)
		}
		if sent := m.messages(); len(sent) != 0 {
			t.Errorf("the mite sent %d messages, want none", len(sent))
		}
	})
}

// dirContent reads each file below dir.
func dirContent(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		files[path] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// deferSignal is a log handler that closes seen when the mite starts to hold a
// desired state.
type deferSignal struct {
	slog.Handler
	seen chan struct{}
	once sync.Once
}

func (h *deferSignal) Enabled(context.Context, slog.Level) bool { return true }

func (h *deferSignal) Handle(_ context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, "deferring apply") {
		h.once.Do(func() { close(h.seen) })
	}
	return nil
}

// TestAgentTasksStateDuringIdleWait holds a desired state in the mailbox, because the
// count of the running builds fails. The message that follows it still applies.
func TestAgentTasksStateDuringIdleWait(t *testing.T) {
	m := newTaskMite(t)
	jenkins := httptest.NewServer(http.NotFoundHandler())
	defer jenkins.Close()
	m.localJenkinsURL, m.cfg.JenkinsURL = jenkins.URL, jenkins.URL
	held := &deferSignal{Handler: slog.DiscardHandler, seen: make(chan struct{})}
	m.Logger = slog.New(held)
	send, _ := m.connect(t)
	send(&mitev1.OperatorMessage{Message: &mitev1.OperatorMessage_DesiredState{
		DesiredState: &mitev1.DesiredStateCommand{Cell: true, ApplyWhen: "idle", MaxDeferSec: 1800, DesiredStateHash: "h"}}})
	await(t, held.seen, "the desired state does not wait")
	send(taskStateMessage(true))
	m.wantState(t, "during the wait", agentTasksOn)
	if waits, _ := m.loadDeferState(); !waits {
		t.Error("the desired state no longer waits")
	}
}
