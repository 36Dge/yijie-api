-- +goose Up
CREATE TABLE personal_sms_recipient_grants (
  id uuid PRIMARY KEY,
  campaign uuid NOT NULL REFERENCES personal_sms_budgets(campaign),
  phone_key bytea NOT NULL REFERENCES personal_phone_subjects(phone_key),
  requested integer NOT NULL CHECK (requested BETWEEN 1 AND 1000000),
  available_before bigint NOT NULL CHECK (available_before >= 0),
  units integer NOT NULL CHECK (units = CASE WHEN available_before=0 THEN requested ELSE 0 END),
  used integer NOT NULL DEFAULT 0 CHECK (used BETWEEN 0 AND units),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE(id,phone_key)
);
CREATE INDEX personal_sms_grants_available ON personal_sms_recipient_grants(campaign,phone_key,created_at,id)
  WHERE used < units;
ALTER TABLE personal_sms_challenges ADD COLUMN recipient_grant_id uuid,
  ADD FOREIGN KEY(recipient_grant_id,phone_key) REFERENCES personal_sms_recipient_grants(id,phone_key);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain operator allocations and dispatch funding records; roll forward'; END $$;
-- +goose StatementEnd
