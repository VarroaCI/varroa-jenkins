// Command livesearch looks for the texts of a live check in the data that
// hack/secrets-engine-live.sh collects. It prints the name of each hit, and never
// a text or a line of the data.
//
//	livesearch -needles FILE tar|json|raw NAME  <DATA
//	livesearch -needles FILE bus DIR...
//	livesearch -needles FILE blobs SINCE
//
// FILE has one record for each text, <kind>=<text>, and a zero byte ends each
// record. The caller gives a pipe, so no text is an argument or a file on a disk.
// The kind js-key is the key of the NATS store, and livesearch does not look for
// it. blobs reads the URL of the bucket from LIVESEARCH_BLOB_URL.
//
// Each hit is one line: hit, the kind, and the name. The last line is done and the
// number of the parts that livesearch read.
package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"gocloud.dev/blob"
	_ "gocloud.dev/blob/azureblob" // The schemes of the record store.
	_ "gocloud.dev/blob/fileblob"
	_ "gocloud.dev/blob/gcsblob"
	_ "gocloud.dev/blob/s3blob"
	"gocloud.dev/gcerrors"
)

func main() {
	if err := command(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "livesearch:", err)
		os.Exit(1)
	}
}

func command(args []string, in io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("livesearch", flag.ContinueOnError)
	needles := flags.String("needles", "", "file with the texts, usually a pipe")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() < 2 {
		return errors.New("the arguments are a format and a name")
	}
	raw, err := os.ReadFile(*needles) //nolint:gosec // The caller names the pipe.
	if err != nil {
		return errors.New("the file of the texts is not readable")
	}
	s, key, err := newSearch(raw, out)
	if err != nil {
		return err
	}
	name := flags.Arg(1)
	switch flags.Arg(0) {
	case "raw":
		err = s.stream(name, in)
	case "tar":
		err = s.tar(name, in)
	case "json":
		err = s.objects(name, in)
	case "bus":
		for _, dir := range flags.Args()[1:] {
			if err = s.bus(dir, key); err != nil {
				break
			}
		}
	case "blobs":
		err = s.blobs(context.Background(), os.Getenv("LIVESEARCH_BLOB_URL"), name)
	default:
		err = fmt.Errorf("no format %q", flags.Arg(0))
	}
	if err != nil {
		return err
	}
	if s.parts == 0 {
		return fmt.Errorf("%s: there was nothing to read", name)
	}
	_, err = fmt.Fprintf(out, "done %d\n", s.parts)
	return err
}

// newSearch reads the records of the texts.
func newSearch(raw []byte, out io.Writer) (s *search, jsKey string, err error) {
	s = &search{out: out, told: map[string]bool{}}
	for _, record := range strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		kind, text, ok := strings.Cut(record, "=")
		switch {
		case !ok || kind == "":
			return nil, "", errors.New("a record is not <kind>=<text>")
		case kind == "js-key":
			jsKey = text
		case len(text) < minNeedle:
			return nil, "", fmt.Errorf("the text of the kind %s has less than %d characters", kind, minNeedle)
		default:
			s.needles = append(s.needles, needle{kind: kind, forms: formsOf(text)})
		}
	}
	if len(s.needles) == 0 {
		return nil, "", errors.New("there is no text to look for")
	}
	return s, jsKey, nil
}

// tar reads each file of an archive. The name of a file is a part of the data.
func (s *search) tar(place string, in io.Reader) error {
	r := tar.NewReader(in)
	for {
		h, err := r.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: the archive is not complete: %w", place, err)
		}
		name := place + "/" + strings.TrimPrefix(h.Name, "./")
		s.look(name, []byte(h.Name+"\n"+h.Linkname))
		if err := s.stream(name, r); err != nil {
			return err
		}
	}
}

// objects reads the output of kubectl: one list or one object.
func (s *search) objects(place string, in io.Reader) error {
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.NewDecoder(in).Decode(&list); err != nil {
		return fmt.Errorf("%s: the objects are not JSON", place)
	}
	for _, raw := range list.Items {
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return fmt.Errorf("%s: an object is not JSON", place)
		}
		s.parts++
		s.look(strings.Join([]string{place, head.Kind, head.Metadata.Namespace, head.Metadata.Name}, "/"), raw)
	}
	// A kind with no object is read too.
	s.parts++
	return nil
}

// bus reads each message of each stream and each key-value bucket in a copy of the
// store of one NATS server. No user of the bus can read all streams, and a consumer
// on a work queue removes its messages, so the check opens a copy.
func (s *search) bus(dir, key string) error {
	if key == "" {
		return errors.New("the store of the bus needs the record js-key")
	}
	stored, err := singleReplica(dir, key)
	if err != nil {
		return err
	}
	srv, err := server.NewServer(&server.Options{
		ServerName: "livesearch", DontListen: true, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: dir, JetStreamKey: key, JetStreamCipher: server.ChaCha,
	})
	if err != nil {
		return fmt.Errorf("open the store of the bus: %w", err)
	}
	srv.Start()
	defer func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	}()
	if !srv.ReadyForConnections(2 * time.Minute) {
		return errors.New("the copy of the bus does not start")
	}
	conn, err := nats.Connect("", nats.InProcessServer(srv))
	if err != nil {
		return err
	}
	defer conn.Close()
	js, err := conn.JetStream(nats.MaxWait(time.Minute))
	if err != nil {
		return err
	}
	var names []string
	for name := range js.StreamNames() {
		names = append(names, name)
	}
	for _, name := range stored {
		if !slices.Contains(names, name) {
			return fmt.Errorf("the copy of the bus does not open the stream %s", name)
		}
	}
	for _, name := range names {
		info, err := js.StreamInfo(name)
		if err != nil {
			return fmt.Errorf("read the stream %s: %w", name, err)
		}
		s.parts++
		for seq := info.State.FirstSeq; seq != 0 && seq <= info.State.LastSeq; seq++ {
			msg, err := js.GetMsg(name, seq)
			if errors.Is(err, nats.ErrMsgNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read the stream %s: %w", name, err)
			}
			data := []byte(msg.Subject + "\n")
			for k, v := range msg.Header {
				data = append(data, k+"="+strings.Join(v, "\n")+"\n"...)
			}
			s.look("bus/"+name, append(data, msg.Data...))
		}
	}
	return nil
}

// blobs reads each object of the bucket that is not older than since. An error has
// the code of the driver and not its text, because that text has the key of the object
// or the URL.
func (s *search) blobs(ctx context.Context, url, since string) error {
	from, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return errors.New("blobs needs the time of the check")
	}
	bucket, err := blob.OpenBucket(ctx, url)
	if err != nil {
		return fmt.Errorf("the bucket does not open: %s", gcerrors.Code(err))
	}
	defer func() { _ = bucket.Close() }()
	for list := bucket.List(nil); ; {
		object, err := list.Next(ctx)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the list of the bucket fails: %s", gcerrors.Code(err))
		}
		if object.IsDir || object.ModTime.Before(from) {
			continue
		}
		name := "blobs/" + object.Key
		s.look(name, []byte(object.Key))
		r, err := bucket.NewReader(ctx, object.Key, nil)
		if err != nil {
			return fmt.Errorf("an object of the bucket does not open: %s", gcerrors.Code(err))
		}
		err = s.stream(name, r)
		if closed := r.Close(); err == nil {
			err = closed
		}
		if err != nil {
			return fmt.Errorf("an object of the bucket is not readable: %s", gcerrors.Code(err))
		}
	}
}
