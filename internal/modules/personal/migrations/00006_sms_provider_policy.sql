-- +goose Up
-- Retain the operator decision and previously funded reservation as history.
-- Old candidate binaries also lose their live recipient allocation table.
ALTER TABLE personal_sms_recipient_grants RENAME TO personal_sms_recipient_grant_history;
ALTER TABLE personal_sms_challenges DROP CONSTRAINT personal_sms_challenges_send_issue_check;
ALTER TABLE personal_sms_challenges ADD CHECK (send_issue IN (
  'access_key','ram_permission','sms_signature','sms_template','template_parameters',
  'sms_scheme','service_not_enabled','billing','frequency_limit','daily_limit','service_busy','recipient',
  'request_parameters','provider_tls','provider_timeout','provider_transport',
  'provider_response','provider_error','verification_failed'
));

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain provider decisions and historical reservations; roll forward'; END $$;
-- +goose StatementEnd
