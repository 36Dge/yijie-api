-- +goose Up
CREATE TABLE personal_daily_cutovers(
    run uuid PRIMARY KEY,
    source_scope uuid NOT NULL UNIQUE,
    source_key bytea NOT NULL UNIQUE CHECK(octet_length(source_key)=32),
    user_id uuid NOT NULL,
    tenant_id uuid NOT NULL UNIQUE,
    manifest text NOT NULL CHECK(manifest ~ '^[0-9a-f]{64}$'),
    stage text NOT NULL CHECK(stage IN ('staged','published')),
    original_workflows jsonb NOT NULL CHECK(jsonb_typeof(original_workflows)='object'),
    component_receipt jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz,
    FOREIGN KEY(user_id,tenant_id) REFERENCES personal_workspaces(user_id,tenant_id),
    CHECK((stage='staged' AND published_at IS NULL) OR (stage='published' AND published_at IS NOT NULL AND component_receipt IS NOT NULL))
);
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Keep source binding and original workflow audit; roll forward'; END $$;
-- +goose StatementEnd
