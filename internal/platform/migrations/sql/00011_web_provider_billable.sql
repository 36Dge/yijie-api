-- +goose Up
-- NULL preserves the distinction between an unknown result and a supplier-confirmed free call.
ALTER TABLE web_operations ADD COLUMN provider_billable boolean;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain provider billing facts for local credit reconciliation'; END $$;
-- +goose StatementEnd
