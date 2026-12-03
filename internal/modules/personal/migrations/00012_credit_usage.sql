-- +goose Up
ALTER TABLE personal_conversation_sends
    ADD COLUMN credit_root uuid,
    ADD COLUMN usage_title text CHECK (length(usage_title) BETWEEN 1 AND 255),
    ADD COLUMN usage_model text CHECK (usage_model ~ '^[A-Za-z0-9._-]{1,128}$');
CREATE UNIQUE INDEX personal_send_credit_root ON personal_conversation_sends(user_id,tenant_id,credit_root)
    WHERE credit_root IS NOT NULL;

-- Setting the default separately leaves legacy rows undated.
ALTER TABLE demo_credit_postings ADD COLUMN recorded_at timestamptz;
ALTER TABLE demo_credit_postings ALTER COLUMN recorded_at SET DEFAULT now();

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain account debit timestamps and display snapshots; roll forward'; END $$;
-- +goose StatementEnd
