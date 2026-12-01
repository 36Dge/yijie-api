-- +goose Up
-- Public posting references belong to this database. Source revision sequences
-- and posting keys remain intact in a separate, non-spendable ledger scope.
ALTER TABLE demo_credit_postings ADD COLUMN posting_id uuid NOT NULL DEFAULT gen_random_uuid();
CREATE UNIQUE INDEX personal_credit_posting_id ON demo_credit_postings(posting_id);

CREATE TABLE personal_credit_imports (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_key bytea NOT NULL UNIQUE CHECK(octet_length(source_key)=32),
    source_scope uuid NOT NULL UNIQUE,
    first_batch uuid NOT NULL,
    user_id uuid NOT NULL,
    tenant_id uuid NOT NULL,
    target_scope uuid NOT NULL UNIQUE,
    archive_scope uuid NOT NULL UNIQUE REFERENCES demo_credit_accounts(scope),
    source_revision bigint NOT NULL CHECK(source_revision BETWEEN 1 AND 9007199254740991),
    source_net bigint NOT NULL CHECK(source_net BETWEEN -9007199254740991 AND 9007199254740991),
    facts_digest bytea NOT NULL CHECK(octet_length(facts_digest)=32),
    published_revision bigint,
    target_before bigint,
    CHECK(source_scope<>archive_scope AND target_scope<>archive_scope AND target_scope<>source_scope),
    CHECK((published_revision IS NULL)=(target_before IS NULL)),
    FOREIGN KEY(user_id,tenant_id) REFERENCES personal_workspaces(user_id,tenant_id),
    FOREIGN KEY(target_scope,user_id,tenant_id) REFERENCES demo_credit_accounts(scope,owner_id,tenant_id),
    FOREIGN KEY(target_scope,published_revision) REFERENCES demo_credit_postings(scope,revision)
);
CREATE TABLE personal_imported_operations (
    binding_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    import_id uuid NOT NULL REFERENCES personal_credit_imports(id),
    operation text NOT NULL,
    UNIQUE(import_id,operation)
);
CREATE TABLE personal_imported_receipts (
    binding_id uuid NOT NULL REFERENCES personal_imported_operations(binding_id),
    receipt text NOT NULL CHECK(receipt ~ '^[0-9a-f]{64}$'),
    quantities jsonb NOT NULL CHECK(jsonb_typeof(quantities)='array'),
    applied boolean NOT NULL DEFAULT false,
    applied_delta bigint,
    CHECK(applied=(applied_delta IS NOT NULL)),
    PRIMARY KEY(binding_id,receipt)
);
CREATE TABLE personal_credit_cursor_secret (
    singleton boolean PRIMARY KEY CHECK(singleton),
    secret bytea NOT NULL CHECK(octet_length(secret)=32)
);
INSERT INTO personal_credit_cursor_secret VALUES(true,uuid_send(gen_random_uuid()) || uuid_send(gen_random_uuid()));

CREATE TABLE personal_credit_posting_details (
    posting_id uuid PRIMARY KEY REFERENCES demo_credit_postings(posting_id),
    coverage text NOT NULL CHECK(coverage IN ('complete','partial','unrecorded'))
);
CREATE TABLE personal_credit_price_lines (
    posting_id uuid NOT NULL REFERENCES personal_credit_posting_details(posting_id),
    ordinal bigint NOT NULL,
    tariff text NOT NULL,
    meter text NOT NULL,
    quantity bigint NOT NULL,
    unit_nano_cny bigint NOT NULL,
    basis text NOT NULL,
    PRIMARY KEY(posting_id,ordinal)
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain imported credit evidence and source claims; roll forward'; END $$;
-- +goose StatementEnd
