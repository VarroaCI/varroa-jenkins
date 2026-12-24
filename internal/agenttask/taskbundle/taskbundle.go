// Package taskbundle holds the rules of the git bundle of a run that the BFF, the
// agent runner, and the operator share: the size limits and the branch name.
package taskbundle

import (
	"fmt"
	"os"
	"strconv"
)

const (
	// EnvMaxBundleBytes is the maximum size of the bundle of one run.
	EnvMaxBundleBytes = "VARROA_AGENT_TASKS_MAX_BUNDLE_BYTES"
	// EnvBucketMaxBytes is the maximum size of the bucket of all bundles.
	EnvBucketMaxBytes = "VARROA_AGENT_TASKS_BUNDLES_MAX_BYTES"
	// EnvWorkDir is the directory in which the operator checks the bundles.
	EnvWorkDir = "VARROA_AGENT_TASKS_WORK_DIR"

	defaultMaxBundleBytes = 32 << 20
	defaultBucketMaxBytes = 1 << 30

	shortIDLen = 12
)

// TargetBranch is the branch of a workspace that holds the target head of a follow-up.
// The in-sandbox program holds the same name.
const TargetBranch = "varroa-target"

// MaxBytesFromEnv returns the maximum size of one bundle.
func MaxBytesFromEnv() (int64, error) { return sizeEnv(EnvMaxBundleBytes, defaultMaxBundleBytes) }

// BucketMaxBytesFromEnv returns the maximum size of the bucket.
func BucketMaxBytesFromEnv() (int64, error) {
	return sizeEnv(EnvBucketMaxBytes, defaultBucketMaxBytes)
}

func sizeEnv(name string, def int64) (int64, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a number of bytes above 0, got %q", name, raw)
	}
	return n, nil
}

// ShortID returns the last 12 characters of a run id. The first characters of a
// run id are its time, so two runs that start close together share them.
func ShortID(runID string) string { return runID[max(0, len(runID)-shortIDLen):] }

// Branch returns the only branch that Varroa pushes for a run.
func Branch(task, runID string) string { return "varroa/" + task + "/" + ShortID(runID) }
