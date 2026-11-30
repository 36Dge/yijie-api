-- +goose Up
ALTER TABLE demo_credit_accounts ADD CONSTRAINT personal_credit_ownership UNIQUE(scope,owner_id,tenant_id);
ALTER TABLE personal_workspaces ADD CONSTRAINT personal_account_owner
  FOREIGN KEY(credit_scope,user_id,tenant_id) REFERENCES demo_credit_accounts(scope,owner_id,tenant_id);
ALTER TABLE demo_credit_accounts ADD CONSTRAINT personal_credit_safe
  CHECK(balance BETWEEN -9007199254740991 AND 9007199254740991 AND revision <= 9007199254740991);
CREATE TABLE personal_sms_identity_binding (
  singleton boolean PRIMARY KEY CHECK(singleton),
  fingerprint bytea NOT NULL CHECK(octet_length(fingerprint)=32),
  campaign uuid NOT NULL
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain the account and SMS identity bindings'; END $$;
-- +goose StatementEnd
