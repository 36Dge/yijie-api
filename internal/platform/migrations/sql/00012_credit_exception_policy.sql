-- +goose Up
ALTER TABLE demo_credit_turns ADD COLUMN began_at_ms bigint,
    ADD COLUMN ended_at_ms bigint, ADD COLUMN orphan_child boolean NOT NULL DEFAULT false;
ALTER TABLE demo_credit_operations ADD COLUMN opened_at timestamptz NOT NULL DEFAULT now(), ADD COLUMN basis text NOT NULL DEFAULT 'supplier',
    ADD COLUMN waived boolean NOT NULL DEFAULT false,
    ADD COLUMN fallback_meter text, ADD COLUMN fallback_quantity bigint,
    ADD COLUMN fallback_after_ms bigint;
CREATE INDEX demo_credit_recovery_due ON demo_credit_operations(scope,fallback_after_ms)
    WHERE receipt IS NULL AND fallback_after_ms IS NOT NULL;
CREATE INDEX demo_credit_root_intervals ON demo_credit_turns(scope,began_at_ms,id)
    WHERE NOT orphan_child AND began_at_ms IS NOT NULL;
CREATE TABLE demo_credit_command_links (
    scope uuid NOT NULL, turn_id uuid NOT NULL, command_id text NOT NULL, physical_id text NOT NULL,
    PRIMARY KEY(scope,turn_id,command_id,physical_id),
    FOREIGN KEY(scope,turn_id) REFERENCES demo_credit_turns(scope,id)
);
CREATE TABLE demo_credit_child_allocations (
    scope uuid NOT NULL, child_id uuid NOT NULL, root_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK(ordinal>=0), points bigint NOT NULL CHECK(points>=0),
    PRIMARY KEY(scope,child_id,root_id), UNIQUE(scope,child_id,ordinal),
    FOREIGN KEY(scope,child_id) REFERENCES demo_credit_turns(scope,id),
    FOREIGN KEY(scope,root_id) REFERENCES demo_credit_turns(scope,id), CHECK(child_id<>root_id)
);
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain credit policy decisions, allocations and postings'; END $$;
-- +goose StatementEnd
