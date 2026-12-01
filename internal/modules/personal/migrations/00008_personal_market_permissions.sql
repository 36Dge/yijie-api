-- +goose Up
-- Install new product capabilities exactly once. Never reinsert a grant for
-- a catalog key that the administrator could already have explicitly revoked.
WITH new_keys AS (
    INSERT INTO permissions(permission_key, description) VALUES
        ('connector.read', 'View the connector catalogue and own installations'),
        ('connector.manage', 'Manage installations in the personal workspace'),
        ('connector.credentials.manage', 'Bind credentials for personally authorized connectors'),
        ('connector.use', 'Request use of an authorized personal connector'),
        ('plugin.manage', 'Manage personal skill installations')
    ON CONFLICT DO NOTHING RETURNING permission_key
), eligible AS (
    SELECT r.id AS role_id, w.tenant_id
    FROM personal_workspaces w
    JOIN users u ON u.id = w.user_id AND u.status = 'active'
    JOIN tenants t ON t.id = w.tenant_id AND t.status = 'active'
    JOIN tenant_memberships m ON (m.user_id,m.tenant_id) = (w.user_id,w.tenant_id) AND m.status = 'active'
    JOIN membership_roles mr ON (mr.user_id,mr.tenant_id) = (w.user_id,w.tenant_id)
    JOIN roles r ON (r.id,r.tenant_id) = (mr.role_id,mr.tenant_id) AND r.role_key = 'tenant_owner' AND r.is_system
    WHERE NOT EXISTS (
        SELECT 1 FROM (VALUES ('workspace.use'), ('plugin.read'), ('store.read')) AS required(permission_key)
        WHERE NOT EXISTS (SELECT 1 FROM role_permissions p
           WHERE (p.role_id,p.tenant_id)=(r.id,r.tenant_id) AND p.permission_key=required.permission_key)
    )
), granted AS (
    INSERT INTO role_permissions(tenant_id,role_id,permission_key)
    SELECT e.tenant_id,e.role_id,k.permission_key FROM eligible e CROSS JOIN new_keys k
    ON CONFLICT DO NOTHING RETURNING tenant_id
)
UPDATE tenants SET authorization_revision=authorization_revision+1, updated_at=now()
WHERE id IN (SELECT tenant_id FROM granted);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Preserve personal role decisions; roll forward'; END $$;
-- +goose StatementEnd
