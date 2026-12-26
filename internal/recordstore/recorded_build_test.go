package recordstore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const (
	// recordedBuildFile holds the requests that two builds of the plugin
	// tests sent to their mite. The plugin test NoStoredValueTest writes it.
	recordedBuildFile = "../../plugin/src/test/resources/org/jenkinsci/plugins/varroamiteauth/secrets/recorded-build.jsonl"
	pluginSources     = "../../plugin/src/main/java/org/jenkinsci/plugins/varroamiteauth"

	recordCommand = "mvn -f plugin/pom.xml -B test -Dtest=NoStoredValueTest -Dvarroa.record=true"

	maxRecordedBytes = 256 * 1024

	// The names of the two builds: one with varroa.withSecrets, and one that
	// names declared credentials.
	recordedStepBuild        = "withSecrets"
	recordedCredentialsBuild = "credentialsId"
)

// recordedHead is the first line of the file.
type recordedHead struct {
	// Sources has the SHA-256 of each class that sends a request or writes
	// a reference, by its path below pluginSources.
	Sources map[string]string `json:"sources"`
	// Values has the SHA-256 of the values of the build, never the values.
	Values string `json:"values"`
}

// recordedRequest is each other line of the file.
type recordedRequest struct {
	Build   string            `json:"build"`
	Route   string            `json:"route"`
	Headers map[string]string `json:"headers"`
	Body    []byte            `json:"body"`
}

func readRecordedBuild(t *testing.T) (recordedHead, []recordedRequest) {
	t.Helper()
	data, err := os.ReadFile(recordedBuildFile)
	if err != nil {
		t.Fatalf("read the recorded build: %v\nWrite it from the root of the repository with JDK 21:\n  %s", err, recordCommand)
	}
	if len(data) > maxRecordedBytes {
		t.Fatalf("the recorded build has %d bytes, want at most %d", len(data), maxRecordedBytes)
	}
	var head recordedHead
	var requests []recordedRequest
	lines := bufio.NewScanner(bytes.NewReader(data))
	lines.Buffer(nil, maxRecordedBytes+1)
	for n := 0; lines.Scan(); n++ {
		if n == 0 {
			err = json.Unmarshal(lines.Bytes(), &head)
		} else {
			var request recordedRequest
			err = json.Unmarshal(lines.Bytes(), &request)
			requests = append(requests, request)
		}
		if err != nil {
			t.Fatalf("line %d of the recorded build: %v", n+1, err)
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatalf("read the recorded build: %v", err)
	}
	return head, requests
}

// requestsOf returns the requests of one build.
func requestsOf(t *testing.T, requests []recordedRequest, build string) []recordedRequest {
	t.Helper()
	of := slices.DeleteFunc(slices.Clone(requests), func(r recordedRequest) bool { return r.Build != build })
	if len(of) == 0 {
		t.Fatalf("the file has no build %s. Write it from the root of the repository with JDK 21:\n  %s", build, recordCommand)
	}
	return of
}

// TestRecordedBuildIsFresh fails when a class of the plugin changed after
// the plugin test wrote the recorded build. The CI does not run the plugin
// tests, so this test is the check that the guard uses the present plugin.
func TestRecordedBuildIsFresh(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob(filepath.Join(pluginSources, "secrets", "*.java"))
	if err != nil || len(files) == 0 {
		t.Fatalf("list the classes of the package secrets: %v, %d files", err, len(files))
	}
	for _, name := range []string{"MiteLoopbackClient", "RunStatePusher", "RestartSourcePusher", "VarroaClaimQueue"} {
		files = append(files, filepath.Join(pluginSources, name+".java"))
	}
	want := make(map[string]string, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read a class: %v", err)
		}
		rel, err := filepath.Rel(pluginSources, file)
		if err != nil {
			t.Fatalf("name a class: %v", err)
		}
		sum := sha256.Sum256(data)
		want[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
	}

	head, _ := readRecordedBuild(t)
	if maps.Equal(head.Sources, want) {
		return
	}
	for name, sum := range want {
		if head.Sources[name] != sum {
			t.Errorf("%s changed after the build was recorded", name)
		}
	}
	for name := range head.Sources {
		if _, ok := want[name]; !ok {
			t.Errorf("%s is gone", name)
		}
	}
	t.Errorf("the recorded build is stale. Write it from the root of the repository with JDK 21:\n  %s", recordCommand)
}
