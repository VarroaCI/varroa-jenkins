package bundle

import (
	"errors"
	"fmt"
	"io"

	"github.com/varroaci/varroa-jenkins/internal/oci"
)

// errInputFault marks an input that this pass could not read, for a cause that
// a later pass can find repaired. A definite answer never carries it: an item
// or a revision that does not exist, or wrong content.
var errInputFault = errors.New("input not read")

// inputFault marks err with errInputFault, unless err is a definite answer. No
// HTTP status is one: a proxy, a login server, or a blob store can send it, and
// a person can push the same digest again, which changes no recorded revision.
func inputFault(err error) error {
	var wrong wrongInputError
	if errors.As(err, &wrong) || errors.Is(err, oci.ErrInvalidArtifact) {
		return err
	}
	return fmt.Errorf("%w: %w", errInputFault, err)
}

// wrongInputError is a definite answer from a fetch step: the source or its
// content is wrong, and the same input gives the same error again.
type wrongInputError struct{ error }

func (e wrongInputError) Unwrap() error { return e.error }

// faultReader keeps the read error of a stream, so that a broken download does
// not look like a wrong archive.
type faultReader struct {
	r   io.Reader
	err error
}

func (f *faultReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err != nil && err != io.EOF {
		f.err = err
	}
	return n, err
}

// extractLayer extracts a gzipped tar layer into targetDir. A failed read of
// the stream carries errInputFault, and a wrong archive does not.
func extractLayer(r io.Reader, targetDir string) error {
	src := &faultReader{r: r}
	err := untarGzip(src, targetDir)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("extract bundle layer: %w", err)
	if src.err != nil {
		return inputFault(err)
	}
	return err
}
