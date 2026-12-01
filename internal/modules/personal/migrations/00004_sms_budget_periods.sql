-- +goose Up
-- The campaign stays bound to the original identity installation. Its lifetime
-- dispatch count remains the high-water mark shared with the legacy service.
CREATE TABLE personal_sms_budget_periods (
  campaign uuid NOT NULL REFERENCES personal_sms_budgets(campaign),
  period_start date NOT NULL CHECK (extract(day FROM period_start) = 1),
  used_before integer NOT NULL CHECK (used_before >= 0),
  capacity integer NOT NULL CHECK (capacity BETWEEN 1 AND 1000000),
  PRIMARY KEY (campaign,period_start)
);
CREATE INDEX personal_sms_attempt_sends ON personal_sms_challenges(attempt_id,issued_at);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain SMS reservations and budget periods; roll forward'; END $$;
-- +goose StatementEnd
