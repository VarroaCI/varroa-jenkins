-- Migration 00052 adds the column "tenant_created_at" to "tenant_placements".
-- It holds the creation time of the Tenant object that the row describes, as
-- the operator of the cluster that holds the object announces it. The run
-- fence of a Tenant with no object on the core cluster reads it.
--
-- NULL means unknown. A row written before this migration keeps NULL until
-- its operator announces the Tenant again, and a NULL value applies no fence.

-- +goose Up

ALTER TABLE varroa.tenant_placements ADD COLUMN tenant_created_at timestamptz;

-- +goose Down

ALTER TABLE varroa.tenant_placements DROP COLUMN IF EXISTS tenant_created_at;
