package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bundle"
)

const (
	testValue   = "kT4vQ9sLx2Wm7RzYb1Nc8HdPf3Jg6AuE"
	testControl = "control-5b1e90ac"
	testKey     = "a-test-key-of-the-store"
)

// searchRun runs one command and answers its output. It fails when the output or
// the error holds a text or the key, or when the command leaves a temporary file.
func searchRun(t *testing.T, in []byte, args ...string) (string, error) {
	t.Helper()
	needles := filepath.Join(t.TempDir(), "needles")
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	records := "value=" + testValue + "\x00control=" + testControl + "\x00js-key=" + testKey + "\x00"
	if err := os.WriteFile(needles, []byte(records), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := command(append([]string{"-needles", needles}, args...), bytes.NewReader(in), &out)
	for _, text := range []string{testValue, testControl, testKey} {
		if strings.Contains(out.String(), text) || err != nil && strings.Contains(err.Error(), text) {
			t.Fatal("the output holds a text or the key")
		}
	}
	if left, _ := os.ReadDir(temp); len(left) != 0 {
		t.Fatalf("%d temporary files stay", len(left))
	}
	return out.String(), err
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	member, err := w.Create("result.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestFindsEachForm plants the text in each form that a place can hold.
func TestFindsEachForm(t *testing.T) {
	window, overlap := windowBytes, overlapBytes
	windowBytes, overlapBytes = 8<<10, 1<<10
	t.Cleanup(func() { windowBytes, overlapBytes = window, overlap })
	encode := func(b []byte) []byte { return []byte(base64.StdEncoding.EncodeToString(b)) }
	plain := []byte("before " + testValue + " after")
	for name, data := range map[string][]byte{
		"plain":                      plain,
		"base64":                     encode([]byte(testValue)),
		"base64 after one byte":      encode([]byte("x" + testValue + "yz")),
		"base64 after two bytes":     encode([]byte("xy" + testValue)),
		"base64 in base64":           encode([]byte(`{"auth":"` + string(encode(plain)) + `"}`)),
		"hexadecimal":                []byte(`\x` + hex.EncodeToString(plain)),
		"gzip":                       gzipped(t, plain),
		"zip":                        zipped(t, plain),
		"a column of a dump":         []byte("1\t\\\\x" + hex.EncodeToString(gzipped(t, plain)) + "\n"),
		"a release of a chart":       encode(encode(gzipped(t, []byte(`{"data":"`+string(encode(plain))+`"}`)))),
		"across the end of a window": append(bytes.Repeat([]byte("."), windowBytes-10), plain...),
	} {
		out, err := searchRun(t, data, "raw", "store")
		if err != nil || out != "hit value \"store\"\ndone 1\n" {
			t.Errorf("%s: %q, %v", name, out, err)
		}
	}
	if out, err := searchRun(t, []byte(strings.ToLower(testValue)), "raw", "store"); err != nil || out != "done 1\n" {
		t.Errorf("another text: %q, %v", out, err)
	}
}

// TestNamesOfHits pins the name of a hit in an archive and in a list of objects,
// and that a name with the text is not in the output.
func TestNamesOfHits(t *testing.T) {
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	for name, body := range map[string]string{"./good": "nothing", "./jobs/log": testValue, "./" + testControl: "x", "./" + testValue: "x"} {
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := searchRun(t, archive.Bytes(), "tar", "jenkins")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`hit value "jenkins/jobs/log"`, `hit control "jenkins/(control)"`, `hit value "jenkins/(the name holds a text)"`, "done 4"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("output %q, want %s", out, want)
		}
	}
	if _, err := searchRun(t, archive.Bytes()[:1300], "tar", "jenkins"); err == nil {
		t.Error("an archive that is not complete passes")
	}
	if _, err := searchRun(t, nil, "tar", "jenkins"); err == nil {
		t.Error("a place with no data passes")
	}

	list, err := json.Marshal(map[string]any{"items": []any{
		map[string]any{"kind": "Secret", "metadata": map[string]any{"name": "a", "namespace": "ns"},
			"data": map[string]string{"k": base64.StdEncoding.EncodeToString([]byte("p:" + testValue))}},
		map[string]any{"kind": "Pod", "metadata": map[string]any{"name": "b", "namespace": "ns"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := searchRun(t, list, "json", "objects"); err != nil || out != "hit value \"objects/Secret/ns/a\"\ndone 3\n" {
		t.Errorf("%q, %v", out, err)
	}
}

// TestFindsMessageInStore reads the encrypted stores of a cluster. Each stream has
// three replicas there, and each store opens in a server that is alone. One server
// can miss the last messages, so the check reads all stores.
func TestFindsMessageInStore(t *testing.T) {
	const size = 3
	routes := make([]*url.URL, size)
	for i := range routes {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		routes[i] = &url.URL{Scheme: "nats", Host: l.Addr().String()}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	}
	dirs, servers := make([]string, size), make([]*server.Server, size)
	for i := range servers {
		dirs[i] = t.TempDir()
		port, err := strconv.Atoi(routes[i].Port())
		if err != nil {
			t.Fatal(err)
		}
		servers[i], err = server.NewServer(&server.Options{ServerName: "server-" + strconv.Itoa(i), Host: "127.0.0.1", Port: -1,
			NoLog: true, NoSigs: true, JetStream: true, StoreDir: dirs[i], JetStreamKey: testKey, JetStreamCipher: server.ChaCha,
			Cluster: server.ClusterOpts{Name: "test", Host: "127.0.0.1", Port: port}, Routes: routes})
		if err != nil {
			t.Fatal(err)
		}
		servers[i].Start()
		t.Cleanup(servers[i].Shutdown)
	}
	conn, err := nats.Connect(servers[0].ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	js, err := conn.JetStream(nats.MaxWait(10 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	queue := &nats.StreamConfig{Name: "queue", Subjects: []string{"queue.>"}, Retention: nats.WorkQueuePolicy, Replicas: size}
	// The cluster needs a leader before it takes a stream.
	for end := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if _, err = js.AddStream(queue); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
	for range 3 {
		if _, err := js.Publish("queue.a", []byte(testValue)); err != nil {
			t.Fatal(err)
		}
	}
	if err := js.DeleteMsg("queue", 2); err != nil {
		t.Fatal(err)
	}
	kv, err := js.CreateKeyValue(&nats.KeyValueConfig{Bucket: "facts", Replicas: size})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.PutString("run", testControl); err != nil {
		t.Fatal(err)
	}
	for _, srv := range servers {
		srv.Shutdown()
		srv.WaitForShutdown()
	}

	if _, err := searchRun(t, nil, "bus", t.TempDir()); err == nil {
		t.Error("a store with no stream passes")
	}
	// Another key opens nothing, and the error names no key.
	if err := setSingleReplica(filepath.Join(dirs[0], "jetstream", "$G", "streams", "queue"), "another-key", "$G", "queue"); err == nil || strings.Contains(err.Error(), "another-key") {
		t.Errorf("another key: %v", err)
	}
	out, err := searchRun(t, nil, append([]string{"bus"}, dirs...)...)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		noTextBelow(t, dir)
	}
	if want := "hit value \"bus/queue\"\n"; !strings.Contains(out, want) {
		t.Errorf("output %q, want %q", out, want)
	}
	if want := "hit control \"bus/KV_facts\"\n"; !strings.Contains(out, want) || !strings.HasSuffix(out, "done 6\n") {
		t.Errorf("output %q, want %q and two streams for each server", out, want)
	}
}

// noTextBelow fails when a file below dir holds a text or the key in clear.
func noTextBelow(t *testing.T, dir string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		for _, text := range []string{testValue, testControl, testKey} {
			if bytes.Contains(data, []byte(text)) {
				t.Errorf("%s holds a text or the key in clear", filepath.Base(path))
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestWorkOfSearchGoes runs the function make_work of the script alone. The directory
// is for one user, and it goes after an end, an error, and each signal.
func TestWorkOfSearchGoes(t *testing.T) {
	script, err := os.ReadFile("../secrets-engine-live.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(script), "\nmake_work() {\n")
	body, _, ok := strings.Cut(rest, "\n}\n")
	if !ok {
		t.Fatal("the script has no make_work")
	}
	// Bash cannot trap a signal that its parent ignores, as nohup does. A signal that
	// this process catches has its default action in a child.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(caught)
	for name, last := range map[string]string{
		"end": "true", "error": "false", "hangup": "kill -HUP $$; sleep 5", "interrupt": "kill -INT $$; sleep 5", "stop": "kill -TERM $$; sleep 5",
	} {
		temp := t.TempDir()
		run := exec.Command("bash", "-c", "set -euo pipefail\nmake_work() {\n"+body+"\n}\nmake_work\n"+
			`mkdir "$work/copy"; echo x >"$work/copy/file"; stat -c %a "$work" "$work/copy" "$work/copy/file"`+"\n"+last)
		run.Env = append(os.Environ(), "TMPDIR="+temp)
		out, err := run.Output()
		if got := strings.Fields(string(out)); !slices.Equal(got, []string{"700", "700", "600"}) {
			t.Errorf("%s: modes %v", name, got)
		}
		if (err == nil) != (name == "end") {
			t.Errorf("%s: the script ends with %v", name, err)
		}
		if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
			t.Errorf("%s: %d entries stay, %v", name, len(left), err)
		}
	}
}

// TestFindsObjectOfBucket reads the objects that are not older than the check.
func TestFindsObjectOfBucket(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for name, at := range map[string]time.Time{"old": now.Add(-time.Hour), "new": now} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(testValue), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LIVESEARCH_BLOB_URL", "file://"+dir)
	out, err := searchRun(t, nil, "blobs", now.Add(-time.Minute).UTC().Format(time.RFC3339))
	if err != nil || out != "hit value \"blobs/new\"\ndone 1\n" {
		t.Errorf("%q, %v", out, err)
	}
	if _, err := searchRun(t, nil, "blobs", now.Add(time.Hour).UTC().Format(time.RFC3339)); err == nil {
		t.Error("a bucket with no new object passes")
	}
}

// TestObjectErrorHoldsNoKey lists an object that does not open. Its key holds the
// value, and searchRun fails when the error has it.
func TestObjectErrorHoldsNoKey(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, testValue), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The driver reads the attributes of an object when it opens it.
	if err := os.WriteFile(filepath.Join(dir, testValue+".attrs"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LIVESEARCH_BLOB_URL", "file://"+dir)
	if _, err := searchRun(t, nil, "blobs", "2000-01-01T00:00:00Z"); err == nil || !strings.Contains(err.Error(), "does not open") {
		t.Errorf("error %v, want an object that does not open", err)
	}
	t.Setenv("LIVESEARCH_BLOB_URL", "none://"+testValue)
	if _, err := searchRun(t, nil, "blobs", "2000-01-01T00:00:00Z"); err == nil {
		t.Error("a bucket with no driver opens")
	}
}

// TestScriptTurnsTraceOff runs the subcommand header, which needs no cluster, with
// the trace of the shell on. The trace has no line after the first test.
func TestScriptTurnsTraceOff(t *testing.T) {
	run := exec.Command("bash", "-x", "../secrets-engine-live.sh", "header", testControl)
	var trace bytes.Buffer
	run.Stderr = &trace
	if out, err := run.Output(); err != nil || len(out) == 0 {
		t.Fatalf("header: %v", err)
	}
	if got := trace.String(); strings.Contains(got, testControl) || strings.Contains(got, "pipefail") || !strings.Contains(got, "the trace of the shell is off") {
		t.Errorf("the trace stays on: %s", got)
	}
}

// TestLiveJobs pins the jobs of the live check. The script looks for the name of the
// first job. The composer and the cell must accept the bundle: each "${" of its items
// is a bundle variable to them, also inside a pipeline script.
func TestLiveJobs(t *testing.T) {
	manifest, err := bundle.ParseManifest("../live-jobs")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../secrets-engine-live.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(script), "\ncontrol=")
	control, _, ok := strings.Cut(rest, "\n")
	if !ok || len(control) < minNeedle {
		t.Fatalf("the script has the control text %q", control)
	}
	for _, file := range manifest.Items {
		items, err := os.ReadFile("../live-jobs/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if ok, message := bundle.ValidateCatalogItem("item", items, nil, ""); !ok {
			t.Errorf("%s: %s", file, message)
		}
		if result := bundle.ValidateContent("", "", string(items), "", nil); !result.Valid {
			t.Errorf("%s: the composer refuses it: %v", file, result.Errors)
		}
		if _, err := bundle.TenantItemsManifest("secrets-check", map[string]string{"items.yaml": string(items)}); err != nil {
			t.Errorf("%s: the cell refuses it: %v", file, err)
		}
		if got := strings.Count(string(items), "'"+control+"'"); got != 2 || !strings.Contains(string(items), "name: "+control+"\n") {
			t.Errorf("%s does not write the control text %q", file, control)
		}
	}
	if len(manifest.Items) != 1 {
		t.Errorf("%d files of items, want 1", len(manifest.Items))
	}
}

// TestLiveForgeJobs checks the bundle that the subcommand forge adds. Its one variable
// is the one that the script sets.
func TestLiveForgeJobs(t *testing.T) {
	if _, err := bundle.ParseManifest("../live-forge"); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../secrets-engine-live.sh")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../live-forge/items.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const variable = "live_forge_remote"
	if !strings.Contains(string(script), "variables: {"+variable+": ") || !strings.Contains(string(raw), "credentialsId: live-forge\n") ||
		!strings.Contains(string(script), "\nforge_id=\"live-forge\"\n") {
		t.Error("the script and the job do not have the same variable and credential id")
	}
	items := strings.ReplaceAll(string(raw), "${"+variable+"}", "http://forge.secrets-check.svc:3000/a/b.git")
	if strings.Contains(items, "${") {
		t.Error("the job has a variable that the script does not set")
	}
	if ok, message := bundle.ValidateCatalogItem("item", []byte(items), nil, ""); !ok {
		t.Error(message)
	}
	if result := bundle.ValidateContent("", "", items, "", nil); !result.Valid {
		t.Errorf("the composer refuses it: %v", result.Errors)
	}
	if _, err := bundle.TenantItemsManifest("secrets-check", map[string]string{"items.yaml": items}); err != nil {
		t.Errorf("the cell refuses it: %v", err)
	}
}
