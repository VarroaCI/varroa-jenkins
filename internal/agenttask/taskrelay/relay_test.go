package taskrelay

import (
	"context"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agenttask/taskapi"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

func TestRelayWithoutConnection(t *testing.T) {
	if _, err := (Relay{}).Apply(context.Background(), "core", taskapi.ApplyRequest{}); err == nil {
		t.Error("apply with no connection answers no error")
	}
	if _, err := (Relay{}).Delete(context.Background(), "core", taskapi.DeleteRequest{}); err == nil {
		t.Error("delete with no connection answers no error")
	}
}

func TestSubjects(t *testing.T) {
	if got := bus.OperatorAgentTasksSubject("core", taskapi.VerbApply); got != "operator.core.agenttasks.apply" {
		t.Errorf("subject = %s", got)
	}
}
