package taskbundle

import "testing"

func TestSizesFromEnv(t *testing.T) {
	if n, err := MaxBytesFromEnv(); err != nil || n != 32<<20 {
		t.Errorf("default bundle limit = %d, %v", n, err)
	}
	if n, err := BucketMaxBytesFromEnv(); err != nil || n != 1<<30 {
		t.Errorf("default bucket limit = %d, %v", n, err)
	}
	t.Setenv(EnvMaxBundleBytes, "4294967296")
	if n, err := MaxBytesFromEnv(); err != nil || n != 1<<32 {
		t.Errorf("bundle limit = %d, %v", n, err)
	}
	for _, raw := range []string{"0", "-1", "3.3554432e+07", "x"} {
		t.Setenv(EnvBucketMaxBytes, raw)
		if _, err := BucketMaxBytesFromEnv(); err == nil {
			t.Errorf("%q passed", raw)
		}
	}
}

func TestBranch(t *testing.T) {
	if got := Branch("fix-flaky", "0193e7c4-5a10-7c3e-9b1f-4d2a6c8e0f17"); got != "varroa/fix-flaky/4d2a6c8e0f17" {
		t.Errorf("branch = %s", got)
	}
}
