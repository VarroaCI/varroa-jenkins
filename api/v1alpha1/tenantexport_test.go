package v1alpha1

import (
	"reflect"
	"testing"
)

// evalTenantExportExactlyOne mirrors:
//
//	(has(self.job)?1:0)+(has(self.locks)?1:0)+(has(self.tasks)?1:0)==1
func evalTenantExportExactlyOne(jobSet, locksSet, tasksSet bool) bool {
	count := 0
	if jobSet {
		count++
	}
	if locksSet {
		count++
	}
	if tasksSet {
		count++
	}
	return count == 1
}

// evalTenantExportJobNonEmpty mirrors:
//
//	!has(self.job) || size(self.job) > 0
func evalTenantExportJobNonEmpty(jobSet bool, job string) bool {
	return !jobSet || len(job) > 0
}

// evalTenantExportJobNoLeadingSlash mirrors:
//
//	!has(self.job) || !self.job.startsWith('/')
func evalTenantExportJobNoLeadingSlash(jobSet bool, job string) bool {
	return !jobSet || len(job) == 0 || job[0] != '/'
}

// evalTenantExportLocksNonEmpty mirrors:
//
//	!has(self.locks) || self.locks.all(l, size(l) > 0)
func evalTenantExportLocksNonEmpty(locksSet bool, locks []string) bool {
	if !locksSet {
		return true
	}
	for _, l := range locks {
		if len(l) == 0 {
			return false
		}
	}
	return true
}

// evalTenantExportCallersNonEmpty mirrors:
//
//	self.callers.all(c, size(c) > 0)
func evalTenantExportCallersNonEmpty(callers []string) bool {
	for _, c := range callers {
		if len(c) == 0 {
			return false
		}
	}
	return true
}

func TestTenantExportCEL(t *testing.T) {
	tests := []struct {
		name         string
		jobSet       bool
		job          string
		locksSet     bool
		locks        []string
		tasksSet     bool
		callers      []string
		wantAccepted bool
	}{
		{
			name:         "a job entry with one caller is accepted",
			jobSet:       true,
			job:          "release/*",
			callers:      []string{"payments"},
			wantAccepted: true,
		},
		{
			name:         "a locks entry with one caller is accepted",
			locksSet:     true,
			locks:        []string{"deploy-prod"},
			callers:      []string{"alpha"},
			wantAccepted: true,
		},
		{
			name:         "no job, no locks, and no tasks is refused",
			callers:      []string{"payments"},
			wantAccepted: false,
		},
		{
			name:         "both job and locks is refused",
			jobSet:       true,
			job:          "release/*",
			locksSet:     true,
			locks:        []string{"deploy-prod"},
			callers:      []string{"payments"},
			wantAccepted: false,
		},
		{
			name:         "a tasks entry with one caller is accepted",
			tasksSet:     true,
			callers:      []string{"alpha"},
			wantAccepted: true,
		},
		{
			name:         "both job and tasks is refused",
			jobSet:       true,
			job:          "review",
			tasksSet:     true,
			callers:      []string{"alpha"},
			wantAccepted: false,
		},
		{
			name:         "both locks and tasks is refused",
			locksSet:     true,
			locks:        []string{"deploy-prod"},
			tasksSet:     true,
			callers:      []string{"alpha"},
			wantAccepted: false,
		},
		{
			name:         "an empty job is refused",
			jobSet:       true,
			job:          "",
			callers:      []string{"payments"},
			wantAccepted: false,
		},
		{
			name:         "a job with a leading slash is refused",
			jobSet:       true,
			job:          "/release",
			callers:      []string{"payments"},
			wantAccepted: false,
		},
		{
			name:         "an empty locks entry is refused",
			locksSet:     true,
			locks:        []string{"deploy-prod", ""},
			callers:      []string{"alpha"},
			wantAccepted: false,
		},
		{
			name:         "an empty callers entry is refused",
			jobSet:       true,
			job:          "release/*",
			callers:      []string{"payments", ""},
			wantAccepted: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			accepted := evalTenantExportExactlyOne(tt.jobSet, tt.locksSet, tt.tasksSet) &&
				evalTenantExportJobNonEmpty(tt.jobSet, tt.job) &&
				evalTenantExportJobNoLeadingSlash(tt.jobSet, tt.job) &&
				evalTenantExportLocksNonEmpty(tt.locksSet, tt.locks) &&
				evalTenantExportCallersNonEmpty(tt.callers)
			if accepted != tt.wantAccepted {
				t.Errorf("accepted = %v, want %v", accepted, tt.wantAccepted)
			}
		})
	}
}

// TestTenantExportDeepCopy asserts the hand-added DeepCopy round trips every
// field, including the three slices, and that the copy shares no backing
// array with the original.
func TestTenantExportDeepCopy(t *testing.T) {
	original := &TenantPipelinesSpec{
		Profile: "lts",
		Exports: []TenantExport{
			{Job: "release/*", Callers: []string{"payments", "search"}},
			{Locks: []string{"deploy-prod", "staging/*"}, Callers: []string{"payments"}},
			{Tasks: []string{"review", "fix"}, Callers: []string{"payments"}},
		},
	}

	got := original.DeepCopy()
	if !reflect.DeepEqual(got, original) {
		t.Fatalf("DeepCopy() = %+v, want %+v", got, original)
	}

	// Mutating the copy's slices must not affect the original.
	got.Exports[0].Callers[0] = "mutated"
	got.Exports[1].Locks[0] = "mutated"
	got.Exports[2].Tasks[0] = "mutated"
	if original.Exports[0].Callers[0] == "mutated" {
		t.Error("DeepCopy shares Callers backing array with the original")
	}
	if original.Exports[1].Locks[0] == "mutated" {
		t.Error("DeepCopy shares Locks backing array with the original")
	}

	if original.Exports[2].Tasks[0] == "mutated" {
		t.Error("DeepCopy shares Tasks backing array with the original")
	}

	// A nil Exports list round trips as nil, not an empty slice.
	nilExports := &TenantPipelinesSpec{Profile: "lts"}
	if got := nilExports.DeepCopy(); got.Exports != nil {
		t.Errorf("DeepCopy() with no Exports = %+v, want nil Exports", got.Exports)
	}
}
