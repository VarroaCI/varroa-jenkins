package oci

import (
	"errors"
	"fmt"
	"io"
	"os"

	godigest "github.com/opencontainers/go-digest"
)

// matchDigest compares the digest of received content with the expected one. A
// mismatch is not ErrInvalidArtifact: the path or the registry sent wrong
// bytes, and a later read can get the right ones.
func matchDigest(got, want godigest.Digest) error {
	if got != want {
		return fmt.Errorf("digest mismatch: the content has %s, want %s", got, want)
	}
	return nil
}

// checkedBlob reads rc to its end and returns the content only when it has the
// digest want. The check comes before the return, because a reader can stop
// before the end of a stream: a tar reader stops at the end marker. A file is
// checked in place, and other content goes through a temporary file, which
// Close removes. checkedBlob closes rc when it does not return it.
func checkedBlob(rc io.ReadCloser, want godigest.Digest) (io.ReadCloser, error) {
	if f, ok := rc.(*os.File); ok {
		return rewindChecked(f, f, want)
	}
	defer func() { _ = rc.Close() }()
	f, err := os.CreateTemp("", "varroa-oci-blob-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary blob file: %w", err)
	}
	return rewindChecked(tempFile{f}, io.TeeReader(rc, f), want)
}

// rewindChecked reads content to its end, compares its digest, and rewinds f,
// which holds the same bytes. It closes f on an error.
func rewindChecked(f io.ReadSeekCloser, content io.Reader, want godigest.Digest) (io.ReadCloser, error) {
	got, err := want.Algorithm().FromReader(content)
	if err == nil {
		err = matchDigest(got, want)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// tempFile is a file that Close removes.
type tempFile struct{ *os.File }

func (t tempFile) Close() error {
	return errors.Join(t.File.Close(), os.Remove(t.Name()))
}
