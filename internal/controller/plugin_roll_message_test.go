package controller

import (
	"reflect"
	"strings"
	"testing"
)

func TestPluginInstallMessageReadsBack(t *testing.T) {
	changes := []string{"+git:5.8", "-git:5.7"}
	for _, cause := range []string{"", rolloutHold{err: errProfileRead}.reason() + "; the plugin roll also waits for an approval"} {
		gotChanges, gotCause := ParsePluginInstallMessage(pluginInstallMessage(changes, cause))
		if !reflect.DeepEqual(gotChanges, changes) || gotCause != cause {
			t.Errorf("read back %q, %q; want %q, %q", gotChanges, gotCause, changes, cause)
		}
	}
	if got := (rolloutHold{err: errProfileRead}).reason(); !strings.HasPrefix(got, RolloutGatesUnreadCause) {
		t.Errorf("reason = %q, want the prefix that the API reads", got)
	}
	if changes, cause := ParsePluginInstallMessage(""); changes != nil || cause != "" {
		t.Errorf("empty message = %q, %q", changes, cause)
	}
}
