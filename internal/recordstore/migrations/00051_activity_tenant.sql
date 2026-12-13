-- Migration 00051 adds the column "tenant" to "activity". It holds the
-- pipelines tenant that the event names (activity.Event.Tenant). An empty
-- value names no tenant. A row written before this migration keeps the
-- empty value, so only a controller grant or a global grant reads it.
--
-- The partial index serves the tenant part of the read scope. The column
-- default is a constant, so the ALTER rewrites no partition. CREATE INDEX
-- on the RANGE-partitioned parent creates a matching index on every
-- existing and future partition.

-- +goose Up

ALTER TABLE varroa.activity ADD COLUMN tenant text NOT NULL DEFAULT '';

CREATE INDEX activity_tenant_idx ON varroa.activity (tenant, ts DESC) WHERE tenant <> '';

-- +goose Down

DROP INDEX IF EXISTS varroa.activity_tenant_idx;

ALTER TABLE varroa.activity DROP COLUMN IF EXISTS tenant;
