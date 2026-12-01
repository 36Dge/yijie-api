-- +goose Up
-- Legacy personal provisioning assigned the seven original capabilities. Only
-- ordinary owners still at the original or one product-upgrade revision receive
-- the newly supported web delegation. Reopening never rewrites their decisions.
WITH granted AS (
 INSERT INTO role_permissions(tenant_id,role_id,permission_key)
 SELECT w.tenant_id,r.id,'web.retrieve' FROM personal_workspaces w
 JOIN users u ON u.id=w.user_id AND u.status='active'
 JOIN tenants t ON t.id=w.tenant_id AND t.status='active' AND t.authorization_revision IN (1,2)
 JOIN tenant_memberships tm ON (tm.user_id,tm.tenant_id)=(w.user_id,w.tenant_id) AND tm.status='active'
 JOIN membership_roles mr ON (mr.user_id,mr.tenant_id)=(w.user_id,w.tenant_id)
 JOIN roles r ON (r.tenant_id,r.id)=(w.tenant_id,mr.role_id) AND r.role_key='tenant_owner' AND r.is_system
 WHERE (SELECT count(*) FROM role_permissions rp WHERE (rp.tenant_id,rp.role_id)=(r.tenant_id,r.id)
   AND rp.permission_key IN ('task.read','task.create','workspace.use','connector.read','plugin.read'))=5
 ON CONFLICT DO NOTHING RETURNING tenant_id
)
UPDATE tenants SET authorization_revision=authorization_revision+1,updated_at=now() WHERE id IN (SELECT tenant_id FROM granted);
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Retain existing personal web authorization decisions; roll forward'; END $$;
-- +goose StatementEnd
