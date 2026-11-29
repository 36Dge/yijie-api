-- +goose Up
CREATE TABLE demo_credit_accounts (
    scope uuid PRIMARY KEY, owner_id uuid NOT NULL, tenant_id uuid NOT NULL,
    balance bigint NOT NULL, revision bigint NOT NULL CHECK (revision >= 1)
);
CREATE TABLE demo_credit_turns (
    scope uuid NOT NULL REFERENCES demo_credit_accounts, id uuid NOT NULL,
    started boolean NOT NULL DEFAULT false, closed boolean NOT NULL DEFAULT false,
    points bigint CHECK (points >= 0), PRIMARY KEY (scope,id)
);
CREATE TABLE demo_credit_postings (
    scope uuid NOT NULL REFERENCES demo_credit_accounts, posting_key text NOT NULL,
    delta bigint NOT NULL, revision bigint NOT NULL, PRIMARY KEY(scope,posting_key),
    UNIQUE(scope,revision)
);
CREATE TABLE demo_credit_operations (
    scope uuid NOT NULL, id text NOT NULL, turn_id uuid NOT NULL,
    tariff text NOT NULL, receipt text,
    PRIMARY KEY(scope,id), FOREIGN KEY(scope,turn_id) REFERENCES demo_credit_turns(scope,id)
);
CREATE INDEX demo_credit_turn_operations ON demo_credit_operations(scope,turn_id);
CREATE TABLE demo_credit_receipts (
    scope uuid NOT NULL, id text NOT NULL, operation text NOT NULL,
    quantities jsonb NOT NULL, PRIMARY KEY(scope,id),
    FOREIGN KEY(scope,operation) REFERENCES demo_credit_operations(scope,id)
);
CREATE TABLE demo_credit_lines (
    scope uuid NOT NULL, receipt text NOT NULL, meter text NOT NULL,
    quantity bigint NOT NULL CHECK (quantity >= 0), unit_nano_cny bigint NOT NULL CHECK (unit_nano_cny >= 0),
    PRIMARY KEY(scope,receipt,meter), FOREIGN KEY(scope,receipt) REFERENCES demo_credit_receipts(scope,id)
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain local credit balances and accepted receipts on rollback'; END $$;
-- +goose StatementEnd
