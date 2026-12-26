package mitev1

import "time"

// ReprovisionStamp answers the time of a reprovision request. ok is false for
// a text that is not a canonical RFC3339Nano time in UTC. Such a text is no
// request, so an annotation edit cannot carry other text to a mite.
func ReprovisionStamp(text string) (stamp time.Time, ok bool) {
	stamp, err := time.Parse(time.RFC3339Nano, text)
	return stamp, err == nil && stamp.UTC().Format(time.RFC3339Nano) == text
}
