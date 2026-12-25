package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
)

const (
	// minNeedle is the shortest text. A shorter one is in unrelated data.
	minNeedle = 12
	// maxDepth bounds the encoded data inside encoded data.
	maxDepth = 6
	// maxUnpacked bounds the bytes of one compressed part.
	maxUnpacked = 512 << 20
)

// windowBytes is the part of a stream in the memory, and overlapBytes the end of a
// window that the next one reads again. A row of a database and a line of a log are
// shorter than the overlap. A test uses smaller ones.
var windowBytes, overlapBytes = 64 << 20, 8 << 20

type needle struct {
	kind  string
	forms [][]byte
}

type search struct {
	needles []needle
	out     io.Writer
	told    map[string]bool
	parts   int
}

// formsOf answers the forms of a text: the text, its JSON, URL, and hexadecimal
// forms, and the Base64 forms that a longer encoded text can hold.
func formsOf(text string) [][]byte {
	forms := map[string]bool{text: true, url.QueryEscape(text): true, url.PathEscape(text): true, hex.EncodeToString([]byte(text)): true}
	if quoted, err := json.Marshal(text); err == nil {
		forms[strings.Trim(string(quoted), `"`)] = true
	}
	for skip := range 3 {
		// The first and the last group of an encoded text also hold the bytes
		// around it.
		encoded := base64.RawStdEncoding.EncodeToString([]byte(strings.Repeat("\x00", skip) + text))
		start, end := (skip*8+5)/6, (skip+len(text))*8/6
		forms[encoded[start:end]] = true
		forms[strings.NewReplacer("+", "-", "/", "_").Replace(encoded[start:end])] = true
	}
	out := make([][]byte, 0, len(forms))
	for f := range forms {
		out = append(out, []byte(f))
	}
	return out
}

// stream reads r in windows.
func (s *search) stream(name string, r io.Reader) error {
	s.parts++
	buf := make([]byte, 0, 64<<10)
	for {
		for len(buf) < windowBytes {
			if len(buf) == cap(buf) {
				buf = append(buf, 0)[:len(buf)]
			}
			n, err := r.Read(buf[len(buf):min(cap(buf), windowBytes)])
			buf = buf[:len(buf)+n]
			if err == io.EOF {
				s.look(name, buf)
				return nil
			}
			if err != nil {
				return fmt.Errorf("the data ends early: %w", err)
			}
		}
		s.look(name, buf)
		buf = append(buf[:0], buf[windowBytes-overlapBytes:]...)
	}
}

// look reports the kind of each text that data holds.
func (s *search) look(name string, data []byte) {
	for _, kind := range s.kindsIn(data, 0) {
		if s.told[kind+" "+name] {
			continue
		}
		s.told[kind+" "+name] = true
		shown := s.shown(name)
		_, _ = fmt.Fprintf(s.out, "hit %s %q\n", kind, shown)
	}
}

// shown answers the name of a hit with no text in it. The control text is the name
// of the job, so it is a part of many paths, and the rest of such a path stays.
func (s *search) shown(name string) string {
	place, _, _ := strings.Cut(name, "/")
	for _, n := range s.needles {
		if n.kind == "control" {
			for _, form := range n.forms {
				name = strings.ReplaceAll(name, string(form), "(control)")
			}
		}
	}
	if len(s.kindsIn([]byte(name), 0)) > 0 {
		return place + "/(the name holds a text)"
	}
	return name
}

var (
	base64Run = regexp.MustCompile(`[A-Za-z0-9+/_-]{24,}`)
	hexRun    = regexp.MustCompile(`\\x[0-9a-f]{24,}`)
	gzipMagic = []byte{0x1f, 0x8b, 0x08}
	zipMagic  = []byte("PK\x03\x04")
)

// kindsIn answers the kinds of the texts in data, and in the compressed and
// encoded data inside it.
func (s *search) kindsIn(data []byte, depth int) []string {
	found := map[string]bool{}
	for _, n := range s.needles {
		for _, form := range n.forms {
			if bytes.Contains(data, form) {
				found[n.kind] = true
				break
			}
		}
	}
	inner := func(part []byte) {
		for _, kind := range s.kindsIn(part, depth+1) {
			found[kind] = true
		}
	}
	if depth < maxDepth && len(found) < len(s.needles) {
		switch {
		case bytes.HasPrefix(data, gzipMagic):
			if r, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
				inner(readSome(r))
			}
		case bytes.HasPrefix(data, zipMagic):
			if r, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err == nil {
				for _, f := range r.File {
					if member, err := f.Open(); err == nil {
						inner(readSome(member))
						_ = member.Close()
					}
				}
			}
		default:
			for _, run := range base64Run.FindAll(data, -1) {
				inner(decoded(run))
			}
			for _, run := range hexRun.FindAll(data, -1) {
				part := make([]byte, (len(run)-2)/2)
				if _, err := hex.Decode(part, run[2:2+2*len(part)]); err == nil {
					inner(part)
				}
			}
		}
	}
	kinds := make([]string, 0, len(found))
	for _, n := range s.needles {
		if found[n.kind] {
			kinds = append(kinds, n.kind)
			delete(found, n.kind)
		}
	}
	return kinds
}

// decoded answers the content of a Base64 run.
func decoded(run []byte) []byte {
	run = run[:len(run)-len(run)%4]
	out, err := base64.StdEncoding.DecodeString(strings.NewReplacer("-", "+", "_", "/").Replace(string(run)))
	if err != nil {
		return nil
	}
	return out
}

// readSome reads a compressed part. A cut part still gives its first bytes.
func readSome(r io.Reader) []byte {
	data, _ := io.ReadAll(io.LimitReader(r, maxUnpacked))
	return data
}
