-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE memberships DROP CONSTRAINT memberships_role_check;
ALTER TABLE memberships ADD CONSTRAINT memberships_role_check CHECK (role IN (
    'organizer', 'agent', 'platform_operator', 'external_ticketing_operator',
    'platform_superadmin', 'network_operator', 'org_admin', 'handover'
));

INSERT INTO roles (name, description) VALUES ('handover', 'Issue products at a session');
-- Stock review notifications use shop.update. The pickup team only needs shop.handover.
INSERT INTO permissions (name, description) VALUES
    ('shop.update', 'Manage product pickup at a session'),
    ('shop.handover', 'Read the pickup list and record product pickup');

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r CROSS JOIN permissions p
WHERE p.name IN ('shop.update', 'shop.handover')
  AND r.org_id IS NULL
  AND (r.name = 'platform_superadmin'
       OR r.name = 'handover' AND p.name = 'shop.handover'
       OR EXISTS (
           SELECT 1 FROM role_permissions rp JOIN permissions existing ON existing.id = rp.permission_id
           WHERE rp.role_id = r.id AND existing.name = 'shop.manage'
       ));

-- +goose Down
SET LOCAL lock_timeout = '5s';

DELETE FROM permissions WHERE name IN ('shop.update', 'shop.handover');
DELETE FROM roles WHERE name = 'handover' AND org_id IS NULL;
DELETE FROM memberships WHERE role = 'handover';
ALTER TABLE memberships DROP CONSTRAINT memberships_role_check;
ALTER TABLE memberships ADD CONSTRAINT memberships_role_check CHECK (role IN (
    'organizer', 'agent', 'platform_operator', 'external_ticketing_operator',
    'platform_superadmin', 'network_operator', 'org_admin'
));
