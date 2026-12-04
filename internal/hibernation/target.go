package hibernation

// SameOriginTarget returns a request URI that the browser reads as a path on
// the page origin. A leading run of slashes or backslashes would make the
// browser read the first segment as a host, so the run collapses to one slash.
// The query string and the rest of the path are kept.
func SameOriginTarget(requestURI string) string {
	i := 0
	for i < len(requestURI) && (requestURI[i] == '/' || requestURI[i] == '\\') {
		i++
	}
	if i == 0 {
		return requestURI
	}
	return "/" + requestURI[i:]
}
