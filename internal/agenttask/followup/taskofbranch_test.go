package followup

import "testing"

func TestTaskOfBranch(t *testing.T) {
	const plain = "varroa/fix/4d2a6c8e0f17"
	for _, name := range []string{
		plain, "origin/" + plain, "refs/heads/" + plain, "refs/remotes/upstream/" + plain,
		"varroa%2Ffix%2F4d2a6c8e0f17",
	} {
		if task, branch, ok := TaskOfBranch(name); !ok || task != "fix" || branch != plain {
			t.Errorf("%s = %q %q %t", name, task, branch, ok)
		}
	}
	for _, name := range []string{"", "main", "varroa/fix", "varroa/fix/4d2a6c8e0f17/x", "varroa/fix/another-long-name", "Varroa/fix/4d2a6c8e0f17", "x/varroa/fix/4d2a6c8e0f17"} {
		if task, _, ok := TaskOfBranch(name); ok {
			t.Errorf("%q names the task %q", name, task)
		}
	}
}
