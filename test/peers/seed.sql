-- The scenario tenant in Org & Membership: active, on the enterprise plan, with the department and the
-- users the scenarios and the smoke test name. Repeatable for the same tenant.
BEGIN;

INSERT INTO tenants (id, slug, name, plan, status, subscription_started_at)
VALUES (:'tenant', 'scenario-' || :'tenant', 'Scenario tenant', 'enterprise', 'active', now())
ON CONFLICT (id) DO NOTHING;

INSERT INTO tenant_departments (tenant_id, department_id)
VALUES (:'tenant', 'f14abc9f-befa-54ff-b57f-c15ab3090062')
ON CONFLICT DO NOTHING;

INSERT INTO tenant_memberships (tenant_id, user_id)
SELECT :'tenant', u::uuid
FROM unnest(ARRAY['018f2d3c-0000-7000-8000-0000000000a1', '018f2d3c-0000-7000-8000-0000000000a2',
                  '019ef700-0000-7001-8001-000000000001', '019ef700-0000-7001-9001-000000000002']) AS u
WHERE NOT EXISTS (SELECT 1 FROM tenant_memberships m WHERE m.tenant_id = :'tenant' AND m.user_id = u::uuid);

INSERT INTO dept_memberships (tenant_id, user_id, tenant_membership_id, department_id, role_level, granted_by)
SELECT m.tenant_id, m.user_id, m.id, 'f14abc9f-befa-54ff-b57f-c15ab3090062', 'approver', m.user_id
FROM tenant_memberships m
WHERE m.tenant_id = :'tenant'
  AND NOT EXISTS (SELECT 1 FROM dept_memberships d WHERE d.tenant_membership_id = m.id);

COMMIT;
