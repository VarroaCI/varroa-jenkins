package recordstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// IntentScheme names one of the eight allocated intent-key schemes.
type IntentScheme string

// The eight allocated intent-key schemes. The withdrawn "webhook" scheme
// does not parse.
const (
	IntentSchemeSCM      IntentScheme = "scm"
	IntentSchemeManual   IntentScheme = "manual"
	IntentSchemeCron     IntentScheme = "cron"
	IntentSchemeRetry    IntentScheme = "retry"
	IntentSchemeUpstream IntentScheme = "upstream"
	IntentSchemeAPI      IntentScheme = "api"
	// IntentSchemeReplay keys a replayed build as
	// replay:<source run id>:<new run id>. The second segment is the new
	// run's own UUIDv7, never a counter, so two replays never share a key.
	IntentSchemeReplay IntentScheme = "replay"
	// IntentSchemeRestart keys a restarted build as
	// restart:<source run id>:<new run id>. The second segment is the new
	// run's own UUIDv7, never a counter, so two restarts never share a key.
	IntentSchemeRestart IntentScheme = "restart"
)

// maxIntentKeyBytes is the length cap D1 places on run_intents.intent_key.
const maxIntentKeyBytes = 512

// ErrInvalidIntentKey is the error ParseIntentKey returns for an unknown
// scheme, an empty segment, or a key over the length cap. The recorder
// maps it to reason_code=INVALID_KEY.
var ErrInvalidIntentKey = errors.New("invalid intent key")

// intentKeyTailSegments maps a scheme to the number of non-empty
// segments its shape requires after the scheme token. A scheme's last
// segment absorbs every remaining colon, so a cron fire-minute keeps its
// own colons intact.
var intentKeyTailSegments = map[IntentScheme]int{
	IntentSchemeSCM:      2,
	IntentSchemeManual:   1,
	IntentSchemeCron:     2,
	IntentSchemeRetry:    1,
	IntentSchemeUpstream: 2,
	IntentSchemeAPI:      1,
	IntentSchemeReplay:   2,
	IntentSchemeRestart:  2,
}

// ParseIntentKey validates key against the eight allocated intent-key
// schemes and returns the matched scheme. It rejects an unknown scheme,
// an empty segment, and a key longer than 512 bytes.
func ParseIntentKey(key string) (IntentScheme, error) {
	if len(key) > maxIntentKeyBytes {
		return "", fmt.Errorf("%w: key exceeds %d bytes", ErrInvalidIntentKey, maxIntentKeyBytes)
	}

	scheme, rest, ok := strings.Cut(key, ":")
	if !ok {
		return "", fmt.Errorf("%w: key has no scheme", ErrInvalidIntentKey)
	}

	tail, known := intentKeyTailSegments[IntentScheme(scheme)]
	if !known {
		return "", fmt.Errorf("%w: unknown scheme %q", ErrInvalidIntentKey, scheme)
	}

	parts := strings.SplitN(rest, ":", tail)
	if len(parts) != tail {
		return "", fmt.Errorf("%w: wrong segment count for scheme %q", ErrInvalidIntentKey, scheme)
	}
	for _, part := range parts {
		if part == "" {
			return "", fmt.Errorf("%w: empty segment in scheme %q", ErrInvalidIntentKey, scheme)
		}
	}

	return IntentScheme(scheme), nil
}

// scriptReplaced answers the script mark of the run that req claims: true when the run
// does not read its script from the definition of its job.
//
// A replay counts, also with an unchanged script, because the ledger compares
// no scripts. A replay or a restart in the Jenkins page has no key of its
// kind, so its claim carries the fact. A restart that Varroa starts copies the script of its source run, so it
// copies the mark of the source. A source whose row is gone counts as
// replaced. A retry reads the definition of the job again, so it has no mark.
func scriptReplaced(ctx context.Context, tx pgx.Tx, req ClaimRequest) (bool, error) {
	if req.ScriptReplaced {
		return true, nil
	}
	scheme, err := ParseIntentKey(req.IntentKey)
	if err != nil {
		return false, err
	}
	switch scheme {
	case IntentSchemeReplay:
		return true, nil
	case IntentSchemeRestart:
		return restartSourceReplaced(ctx, tx, req.IntentKey)
	default:
		return false, nil
	}
}

// restartSourceReplaced reads the source run that a restart key names. The
// read uses the run identifier alone, which is unique. The key of the source
// also decides, because a recorder replica of an earlier version writes a
// replay intent with no mark.
func restartSourceReplaced(ctx context.Context, tx pgx.Tx, restartKey string) (bool, error) {
	source, err := uuid.Parse(strings.Split(restartKey, ":")[1])
	if err != nil {
		return true, nil //nolint:nilerr // A key that names no valid run names a lost source.
	}
	var replaced bool
	err = tx.QueryRow(ctx, `
		SELECT script_replaced OR intent_key LIKE 'replay:%'
		FROM varroa.run_intents WHERE run_id = $1
	`, source).Scan(&replaced)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("read the script mark of the source run: %w", err)
	}
	return replaced, nil
}
