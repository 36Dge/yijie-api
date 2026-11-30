-- +goose Up
CREATE TABLE personal_workspaces (
  user_id uuid PRIMARY KEY REFERENCES users(id),
  tenant_id uuid NOT NULL UNIQUE REFERENCES tenants(id),
  credit_scope uuid NOT NULL UNIQUE REFERENCES demo_credit_accounts(scope),
  UNIQUE(user_id,tenant_id),
  FOREIGN KEY(tenant_id,user_id) REFERENCES tenant_memberships(tenant_id,user_id)
);
CREATE TABLE personal_conversation_sends (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id uuid NOT NULL, user_id uuid NOT NULL,
  operation_id uuid NOT NULL, conversation_ref uuid NOT NULL, intent_revision uuid NOT NULL,
  existing_task_id uuid REFERENCES tasks(id), task_id uuid NOT NULL REFERENCES tasks(id),
  host_instance_id uuid NOT NULL, deadline timestamptz NOT NULL,
  state text NOT NULL CHECK(state IN ('accepted','dispatching','confirmed','unknown','closed')),
  thread_id uuid, turn_id uuid, created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE(tenant_id,user_id,operation_id),
  UNIQUE(thread_id,turn_id),
  FOREIGN KEY(user_id,tenant_id) REFERENCES personal_workspaces(user_id,tenant_id),
  CHECK ((thread_id IS NULL) = (turn_id IS NULL))
);
CREATE UNIQUE INDEX personal_first_conversation ON personal_conversation_sends(tenant_id,user_id,conversation_ref)
  WHERE existing_task_id IS NULL;

-- Short-lived verification state is separate from product identity. No phone
-- number, provider secret or SMS code is persisted here.
CREATE TABLE personal_sms_ledger (
  phone_key bytea PRIMARY KEY CHECK(octet_length(phone_key)=32),
  active_challenge uuid, next_send timestamptz, failures int NOT NULL DEFAULT 0,
  failure_window timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE personal_sms_challenges (
  id uuid PRIMARY KEY, attempt_id uuid NOT NULL, intent_id uuid NOT NULL UNIQUE,
  phone_key bytea NOT NULL REFERENCES personal_sms_ledger(phone_key),
  phase text NOT NULL CHECK(phase IN ('sending','sent','verifying','consumed','expired','unknown')),
  phone_box bytea,
  expires_at timestamptz NOT NULL, resend_at timestamptz NOT NULL,
  failures int NOT NULL DEFAULT 0, issued_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX personal_sms_recent ON personal_sms_challenges(phone_key,issued_at);
CREATE TABLE personal_sms_budgets (
  campaign uuid PRIMARY KEY, used int NOT NULL DEFAULT 0 CHECK(used>=0)
);
CREATE TABLE personal_phone_subjects (
  phone_key bytea PRIMARY KEY CHECK(octet_length(phone_key)=32), subject uuid NOT NULL UNIQUE DEFAULT gen_random_uuid()
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain personal identities, awards and dispatch evidence; roll forward'; END $$;
-- +goose StatementEnd
