-- +goose Up
CREATE TABLE personal_credit_claims (
    user_id uuid NOT NULL,
    tenant_id uuid NOT NULL,
    scope uuid NOT NULL,
    operation_id uuid NOT NULL,
    claim_number smallint NOT NULL CHECK (claim_number BETWEEN 1 AND 4),
    revision bigint NOT NULL CHECK (revision > 1),
    balance_after bigint NOT NULL CHECK (balance_after BETWEEN -9007199254740991 AND 9007199254740991),
    PRIMARY KEY (user_id, claim_number),
    UNIQUE (user_id, operation_id),
    UNIQUE (scope, revision),
    FOREIGN KEY (user_id, tenant_id) REFERENCES personal_workspaces(user_id, tenant_id),
    FOREIGN KEY (scope, user_id, tenant_id) REFERENCES demo_credit_accounts(scope, owner_id, tenant_id),
    FOREIGN KEY (scope, revision) REFERENCES demo_credit_postings(scope, revision)
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain credit grant receipts and lifetime counts; roll forward'; END $$;
-- +goose StatementEnd
