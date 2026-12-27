package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/varroaci/varroa-jenkins/internal/agent"
)

// FromPool returns a store on an existing pool, such as the one the Tenant agent
// runner already holds. It checks the schema at once, so the runner fails fast
// when the schema is too old or the database does not answer. The caller owns
// the pool and closes it.
func FromPool(ctx context.Context, pool *pgxpool.Pool, o Options) (*Postgres, error) {
	p := &Postgres{pool: pool, o: o}
	if err := p.CheckSchema(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// Pool returns the pool the store runs on.
func (p *Postgres) Pool() *pgxpool.Pool { return p.pool }

// insertSessionSQL inserts one session row. $23 is the deadline of the insert, or null. The
// clock of the database decides, so a wrong clock of a replica has no effect.
const insertSessionSQL = `
	INSERT INTO varroa.agent_sessions (id, kind, principal, tenant, cluster, trigger, context,
	  provider, model, key_source, data_sharing, instructions_sha, tenant_agent_generation,
	  state, skip_reason, lease_owner, lease_expires_at, started_at, ended_at,
	  reported_at, exit_code, pull_request)
	SELECT $1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22
	WHERE $23::timestamptz IS NULL OR clock_timestamp() <= $23::timestamptz`

// errDeadline means that the database clock is after the deadline of an insert.
var errDeadline = errors.New("the deadline of the insert passed")

// createSessionTx inserts one session row and its events in tx. The caller
// normalizes the events and sets now. It returns the session with its
// defaults filled and the stored events. With a deadline that passed, it writes
// nothing and returns errDeadline.
func createSessionTx(ctx context.Context, tx pgx.Tx, s agent.Session, evs []agent.EventInput, now time.Time, deadline *time.Time) (agent.Session, []agent.Event, error) {
	ctxRaw, err := json.Marshal(s.Context)
	if err != nil {
		return agent.Session{}, nil, fmt.Errorf("%w: context: %v", ErrInvalid, err)
	}
	tag, err := tx.Exec(ctx, insertSessionSQL,
		s.ID, string(s.Kind), s.Principal, s.Tenant, s.Cluster, s.Trigger, string(ctxRaw),
		s.Provider, s.Model, string(s.KeySource), string(s.DataSharing), s.InstructionsSHA,
		s.TenantAgentGeneration, string(s.State), nullable(string(s.SkipReason)),
		nullable(s.LeaseOwner), s.LeaseExpiresAt, s.StartedAt, s.EndedAt,
		s.ReportedAt, s.ExitCode, s.PullRequest, deadline,
	)
	if err != nil {
		return agent.Session{}, nil, fmt.Errorf("insert session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return agent.Session{}, nil, errDeadline
	}
	out, err := appendEvents(ctx, tx, s.ID, evs, now)
	if err != nil {
		return agent.Session{}, nil, err
	}
	s.FirstMessage = firstMessageOf(out)
	return s, out, nil
}

// CreateUnderLock runs fn in one transaction that holds the advisory lock
// named by lockKey. Two creates with one key run one after the other, so a
// check made in fn cannot pass twice. When fn returns ok, the session it
// returns is inserted in the same transaction with the events it returns, and
// created is true. When ok is false, nothing is written.
//
// The store's clock fills the session defaults. The database clock is never
// read, so tests control the time.
func (p *Postgres) CreateUnderLock(ctx context.Context, lockKey string,
	fn func(ctx context.Context, tx pgx.Tx) (agent.Session, []agent.EventInput, bool, error),
) (agent.Session, []agent.Event, bool, error) {
	return p.createUnderLock(ctx, lockKey, nil, fn)
}

// CreateUnderLockBefore is CreateUnderLock with a deadline. The insert reads the clock of
// the database, so the wait for the lock and the time of fn count. After the deadline it
// answers expired, and the whole transaction is rolled back.
func (p *Postgres) CreateUnderLockBefore(ctx context.Context, lockKey string, deadline time.Time,
	fn func(ctx context.Context, tx pgx.Tx) (agent.Session, []agent.EventInput, bool, error),
) (s agent.Session, events []agent.Event, created, expired bool, err error) {
	s, events, created, err = p.createUnderLock(ctx, lockKey, &deadline, fn)
	if errors.Is(err, errDeadline) {
		return agent.Session{}, nil, false, true, nil
	}
	return s, events, created, false, err
}

func (p *Postgres) createUnderLock(ctx context.Context, lockKey string, deadline *time.Time,
	fn func(ctx context.Context, tx pgx.Tx) (agent.Session, []agent.EventInput, bool, error),
) (agent.Session, []agent.Event, bool, error) {
	if err := p.requireSchema(ctx); err != nil {
		return agent.Session{}, nil, false, err
	}
	var out agent.Session
	var evs []agent.Event
	created := false
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
			return fmt.Errorf("take create lock: %w", err)
		}
		s, in, ok, err := fn(ctx, tx)
		if err != nil || !ok {
			return err
		}
		now := p.now()
		s, err = fillSession(s, now)
		if err != nil {
			return err
		}
		normalized, err := normalizeEvents(in)
		if err != nil {
			return err
		}
		out, evs, err = createSessionTx(ctx, tx, s, normalized, now, deadline)
		if err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return agent.Session{}, nil, false, err
	}
	return out, evs, created, nil
}

// SetInstructionsSHA records the instructions revision and appends one event
// in one transaction. It holds the same guard as AppendEvent: the session must
// be running under owner.
func (p *Postgres) SetInstructionsSHA(ctx context.Context, id uuid.UUID, owner, sha string, ev agent.EventInput) error {
	if err := p.requireSchema(ctx); err != nil {
		return err
	}
	evs, err := normalizeEvents([]agent.EventInput{ev})
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if err := guardTx(ctx, tx, id, Guard{States: []agent.SessionState{agent.StateRunning}, LeaseOwner: owner}); err != nil {
			return err
		}
		if err := update(ctx, tx, `UPDATE varroa.agent_sessions SET instructions_sha = $2 WHERE id = $1`, id, sha); err != nil {
			return err
		}
		_, err := appendEvents(ctx, tx, id, evs, p.now())
		return err
	})
}

// PutTenantAgentUnattended sets one TenantAgent's unattended grant on the global
// scope, keyed namespace/name. A nil grant removes the entry. Only the key
// named here changes; the other settings keys stay as they are.
func (p *Postgres) PutTenantAgentUnattended(ctx context.Context, key string, grant *agent.UnattendedGrant, by string) error {
	return putGrant(ctx, p, "tenant_agent_unattended", key, grant, by)
}

// PutAgentTaskUnattended sets one AgentTask's unattended grant on the global
// scope, keyed namespace/name. A nil grant removes the entry.
func (p *Postgres) PutAgentTaskUnattended(ctx context.Context, key string, grant *agent.TaskGrant, by string) error {
	return putGrant(ctx, p, "agent_task_unattended", key, grant, by)
}

// putGrant writes one entry of the grant map that settingsKey names. A nil
// grant removes the entry. One statement changes the entry, so two writers of
// different entries keep both.
func putGrant[T any](ctx context.Context, p *Postgres, settingsKey, key string, grant *T, by string) error {
	if err := p.requireSchema(ctx); err != nil {
		return err
	}
	now := p.now()
	var tag pgconn.CommandTag
	var err error
	if grant == nil {
		tag, err = p.pool.Exec(ctx, `
			UPDATE varroa.agent_settings
			SET settings = settings #- ARRAY[$1::text, $2::text],
			    updated_at = $3, updated_by = $4
			WHERE scope = 'global'`, settingsKey, key, now, by)
	} else {
		entry, merr := json.Marshal(grant)
		if merr != nil {
			return fmt.Errorf("%w: grant: %v", ErrInvalid, merr)
		}
		tag, err = p.pool.Exec(ctx, `
			UPDATE varroa.agent_settings
			SET settings = jsonb_set(COALESCE(settings, '{}'::jsonb), ARRAY[$1::text],
			      COALESCE(settings->$1::text, '{}'::jsonb) || jsonb_build_object($2::text, $3::jsonb)),
			    updated_at = $4, updated_by = $5
			WHERE scope = 'global'`, settingsKey, key, string(entry), now, by)
	}
	if err != nil {
		return fmt.Errorf("put grant %s: %w", settingsKey, err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: global settings row missing", ErrNotFound)
	}
	return nil
}
