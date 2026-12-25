package secretredact

import (
	"regexp"
	"slices"
	"strings"
)

var (
	// urlRun matches the first URL of a text up to the next white space. More
	// URLs can follow in the same run.
	urlRun = regexp.MustCompile(urlScheme + `\S*`)
	// urlStart matches the scheme of each URL in a run.
	urlStart = regexp.MustCompile(urlScheme)
	// urlHost matches a host with an optional port.
	urlHost = regexp.MustCompile(`^(\[[^\[\]]*\]|[^:]*)(:[0-9]*)?$`)
)

const (
	urlScheme = `[A-Za-z][A-Za-z0-9+.-]*://`

	// urlClosers are the characters that can close a URL in a message.
	urlClosers = "\\<>\"'`,;)}"

	// minValueLen is the shortest value that Values replaces everywhere. A
	// shorter one is a part of many plain words, and no usable secret.
	minValueLen = 4
)

// URLs replaces the user info and the query of each URL in text with ***. A
// token can be the user name, and a signed URL has its signature in the query.
//
// A query hides the text up to the next white space, because a query can hold
// a quote or a comma before the signature. The closing characters stay.
func URLs(text string) string {
	return urlRun.ReplaceAllStringFunc(text, func(run string) string {
		var out strings.Builder
		starts := urlStart.FindAllStringIndex(run, -1)
		for i, start := range starts {
			end := len(run)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			url := run[start[0]:end]
			out.WriteString(URL(url))
			if strings.Contains(url, "?") {
				out.WriteString(run[len(strings.TrimRight(run, urlClosers+":.")):])
				break
			}
		}
		return out.String()
	})
}

// URL does the work of URLs for one URL. It also takes the short git form
// user@host:path. The user name git stays, because it is no secret. A text that
// does not parse becomes ***.
func URL(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		user, host, found := strings.Cut(raw, "@")
		if !found || user == "git" || strings.ContainsAny(user, ":/") {
			return raw
		}
		return "***@" + host
	}
	scheme += "://"
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	host, tail, user := rest[:end], rest[end:], ""
	if at := strings.LastIndex(host, "@"); at >= 0 {
		if user = "***@"; host[:at] == "git" {
			user = "git@"
		}
		host = host[at+1:]
	}
	name := host
	if i := strings.IndexAny(host, urlClosers); i >= 0 {
		name = host[:i]
	}
	// An at sign after the host shows a password with a raw "/", "?", or "#",
	// unless it starts a digest.
	if !urlHost.MatchString(name) || strings.Contains(strings.ReplaceAll(tail, "@sha256:", ""), "@") {
		return scheme + "***"
	}
	if path, query, found := strings.Cut(tail, "?"); found && query != "" {
		tail = path + "?***"
	}
	return scheme + user + host + tail
}

// Values replaces each of values in text with ***. A value before an at sign
// goes at each length, and any other value from minValueLen on. The user name
// git stays.
func Values(text string, values ...string) string {
	values = slices.Clone(values)
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	// The longest value goes first, because it can hold a shorter one.
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, value := range values {
		switch {
		case value == "" || value == "git":
		case len(value) < minValueLen:
			text = strings.ReplaceAll(text, value+"@", "***@")
		default:
			text = strings.ReplaceAll(text, value, "***")
		}
	}
	return text
}

// URLError returns err with the text that URLs gives. errors.Is and errors.As
// still find the errors that err wraps.
func URLError(err error) error { return withText(err, URLs) }

// ValuesError returns err with the text that Values gives, as URLError does.
func ValuesError(err error, values ...string) error {
	return withText(err, func(text string) string { return Values(text, values...) })
}

func withText(err error, scrub func(string) string) error {
	if err == nil {
		return nil
	}
	text := scrub(err.Error())
	if text == err.Error() {
		return err
	}
	return scrubbedError{text: text, err: err}
}

type scrubbedError struct {
	text string
	err  error
}

func (e scrubbedError) Error() string { return e.text }
func (e scrubbedError) Unwrap() error { return e.err }
