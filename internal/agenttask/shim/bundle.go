package shim

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// bundleRef names the head of the commits. A range of a bundle needs a named
	// ref on its right side.
	bundleRef = "refs/heads/varroa-out"
	// bundleTimeout bounds the git steps, and each upload on its own.
	bundleTimeout = 5 * time.Minute
)

// sendBundle sends the commits above the base commit and above target, the target
// head of a follow-up or an empty string. A change that is not committed is not in the
// bundle. No new commit means no bundle.
func sendBundle(ctx context.Context, cfg Config, rep *reporter, target string, env []string) error {
	gitCtx, cancel := context.WithTimeout(ctx, bundleTimeout)
	defer cancel()
	commits := []string{bundleRef, "^" + cfg.BaseCommit}
	if target != "" {
		commits = append(commits, "^"+target)
	}
	if err := git(gitCtx, cfg.Workspace, env, []string{"update-ref", bundleRef, "HEAD"}); err != nil {
		return err
	}
	count, err := gitOutput(gitCtx, cfg.Workspace, env, append([]string{"rev-list", "--count"}, commits...))
	if err != nil {
		return err
	}
	// git refuses a bundle with no commit.
	if strings.TrimSpace(count) == "0" {
		return nil
	}
	dir, err := os.MkdirTemp("", "varroa-bundle-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) //nolint:errcheck // The sandbox ends after this step.
	file := filepath.Join(dir, "bundle")
	if err := git(gitCtx, cfg.Workspace, env, append([]string{"bundle", "create", file}, commits...)); err != nil {
		return err
	}
	return rep.bundle(ctx, file)
}

// bundle uploads the file as a stream.
func (r *reporter) bundle(ctx context.Context, file string) error {
	client := newClient(r.cfg.TrustBundle, bundleTimeout)
	client.Transport.(*http.Transport).ExpectContinueTimeout = 5 * time.Second
	_, err := r.repeat(ctx, http.MethodPut, func() ([]byte, error) { return nil, r.upload(ctx, client, file) })
	return err
}

func (r *reporter) upload(ctx context.Context, client *http.Client, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck // The file is only read.
	info, err := f.Stat()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.base+"bundle", f)
	if err != nil {
		return err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Authorization", "Bearer "+placeholder)
	req.Header.Set("Content-Type", "application/octet-stream")
	// The server can refuse the size before the body goes out.
	req.Header.Set("Expect", "100-continue")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // The body is dropped.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusError(resp.StatusCode)
	}
	return nil
}
