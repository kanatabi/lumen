-- 0019_finance_scope.sql — the finance application's RBAC catalog entries
-- (owner decisions 2026-11-29; ADR D7, Tech Spec §7.1).
--
-- ADMIN PLANE ONLY. The scope catalog is admin-owned (ADR D7: the admin
-- plane is control + identity); the cms finance routes receive their scopes
-- through bearer introspection, exactly like the tasks trio. A cms-only
-- database never sees this file, which is the classification's point.
--
-- The grammar is <domain>:<verb>, where the verb may carry dotted actions
-- (finance:plan.read). `finance:read` is the BROAD read and implies every
-- granular read in the service's permission projection; writes are granular
-- only — there is deliberately no finance:write.
--
-- ON CONFLICT DO NOTHING keeps the migration idempotent for a legacy role=all
-- database and for any scope an operator already onboarded through the portal
-- (the runtime catalog stays portal-managed; this file is the bootstrap seed).

INSERT INTO scopes (scope, description) VALUES
	('finance:read', 'finance: all read surfaces (implies the granular finance reads)'),
	('finance:workspace.read', 'finance: workspace settings and member list'),
	('finance:plan.read', 'finance: plans, periods, budget lines and aggregate progress'),
	('finance:expense.read', 'finance: individual expenses and basket items'),
	('finance:analysis.read', 'finance: analysis, savings, debt and cash views'),
	('finance:contribution.read', 'finance: savings links and contribution history'),
	('finance:plan.write', 'finance: create and edit plans, periods and categories'),
	('finance:budget.write', 'finance: edit budget allocations and debt/card commitments'),
	('finance:expense.write', 'finance: add, edit and delete expenses and basket items'),
	('finance:contribution.write', 'finance: create and confirm savings and workspace contributions'),
	('finance:workspace.manage', 'finance: workspace settings, invites, members and roles')
ON CONFLICT (scope) DO NOTHING;
