-- +goose Up
-- Earlier challenges have no recoverable supplier diagnostic. Keep those NULL.
ALTER TABLE personal_sms_challenges
  DROP CONSTRAINT personal_sms_challenges_phase_check,
  ADD CONSTRAINT personal_sms_challenges_phase_check
    CHECK (phase IN ('sending','sent','verifying','consumed','expired','unknown','rejected')),
  ADD COLUMN send_request_id uuid,
  ADD COLUMN send_issue text CHECK (send_issue IN (
    'access_key','ram_permission','sms_signature','sms_template','template_parameters',
    'sms_scheme','service_not_enabled','billing','frequency_limit','recipient',
    'request_parameters','provider_tls','provider_timeout','provider_transport',
    'provider_response','provider_error'
  ));

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain SMS send decisions; roll forward'; END $$;
-- +goose StatementEnd
