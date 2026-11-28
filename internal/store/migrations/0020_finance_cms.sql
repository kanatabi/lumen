-- 0020_finance_cms.sql — the finance application's CMS-PLANE schema
-- (owner decisions 2026-11-29; ADR D1-D14, Tech Spec §3).
--
-- WHY CMS: finance is member-facing app data, not control-plane identity.
-- The module lives in internal/finance and mounts at /admin/finance/v1 on
-- the cms plane; its tables live in each environment's database. There is
-- no new database, no new DSN and no cross-plane query.
--
-- IDENTITY BOUNDARY: every user column is a bare UUID with NO foreign key.
-- The admin plane's token-gated identity door owns usernames and display
-- names; finance stores only ids and resolves names through the existing
-- LUMEN_IDENTITY_TOKEN directory. Only same-database finance references
-- are real FKs.
--
-- MONEY: BIGINT minor units (IDR has no minor digits in practice, but the
-- column contract stays integer cents so a future currency switch never
-- changes the type). Assets are positive; liabilities (credit_card, loan)
-- are negative. finance_accounts.balance_minor is a maintained Postgres
-- projection, updated in the same transaction as its ledger entry — never
-- a cache server. Dates are DATE (calendar truth), audit stamps are
-- TIMESTAMPTZ.
--
-- CONCURRENCY: user-edited aggregates carry `version` (optimistic
-- If-Match); budget lines are independent resources so two admins editing
-- different categories never conflict. Unique indexes are the hard
-- invariants (one period per start, one budget line per category, one
-- contribution per link+due date) and map to 409.
--
-- SOFT REMOVAL: archived_at on workspaces/accounts/categories; plans and
-- links use status (active|archived, active|paused|completed|unlinked);
-- expenses/ledger use deleted_at. Nothing purges in MVP.
--
-- DEFERRED (deliberately absent): barcode products, FX rate tables, receipt
-- attachments and summary rollups. The currency/fx_rate fields exist so the
-- later work is additive.

-- ---------------------------------------------------------------------
-- 3.1 workspaces: the privacy boundary by membership, not a kind column.
-- A one-member workspace is private by fact.
-- ---------------------------------------------------------------------
CREATE TABLE finance_workspaces (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	name TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 80),
	default_currency CHAR(3) NOT NULL DEFAULT 'IDR'
		CHECK (default_currency ~ '^[A-Z]{3}$'),
	timezone TEXT NOT NULL DEFAULT 'Asia/Jakarta',
	created_by UUID,
	archived_at TIMESTAMPTZ,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX finance_workspaces_live_idx ON finance_workspaces(created_at)
	WHERE archived_at IS NULL;

-- 3.2 members: workspace roles (admin|member), multiple admins allowed.
CREATE TABLE finance_workspace_members (
	workspace_id UUID NOT NULL REFERENCES finance_workspaces(id) ON DELETE CASCADE,
	user_id UUID NOT NULL,
	role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin','member')),
	invited_by UUID,
	joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (workspace_id, user_id)
);
CREATE INDEX finance_workspace_members_user_idx
	ON finance_workspace_members(user_id);

-- 3.3 invites: 7-day TTL, one pending invitation per (workspace, invitee);
-- re-inviting upserts the expiry. Accept/decline delete the row.
CREATE TABLE finance_workspace_invites (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	workspace_id UUID NOT NULL REFERENCES finance_workspaces(id) ON DELETE CASCADE,
	inviter_id UUID NOT NULL,
	invitee_id UUID NOT NULL,
	role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin','member')),
	expires_at TIMESTAMPTZ NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX finance_workspace_invites_pending_idx
	ON finance_workspace_invites(workspace_id, invitee_id);
CREATE INDEX finance_workspace_invites_invitee_idx
	ON finance_workspace_invites(invitee_id);

-- 3.4 accounts: workspace-level money containers. A credit card or loan is
-- a liability account whose balance starts negative; its purchases are
-- expenses and its payments are transfers.
CREATE TABLE finance_accounts (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	workspace_id UUID NOT NULL REFERENCES finance_workspaces(id) ON DELETE CASCADE,
	name TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 60),
	type TEXT NOT NULL CHECK (type IN ('cash','bank','ewallet','credit_card','loan')),
	currency CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
	opening_balance_minor BIGINT NOT NULL DEFAULT 0,
	balance_minor BIGINT NOT NULL DEFAULT 0,
	credit_limit_minor BIGINT CHECK (credit_limit_minor IS NULL OR credit_limit_minor >= 0),
	statement_day SMALLINT CHECK (statement_day IS NULL OR statement_day BETWEEN 1 AND 28),
	due_day SMALLINT CHECK (due_day IS NULL OR due_day BETWEEN 1 AND 28),
	interest_rate_bps INTEGER CHECK (interest_rate_bps IS NULL OR interest_rate_bps >= 0),
	archived_at TIMESTAMPTZ,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	CHECK (credit_limit_minor IS NULL OR type = 'credit_card'),
	CHECK (statement_day IS NULL OR type = 'credit_card'),
	CHECK (due_day IS NULL OR type = 'credit_card'),
	CHECK (interest_rate_bps IS NULL OR type IN ('credit_card','loan'))
);
CREATE INDEX finance_accounts_workspace_idx ON finance_accounts(workspace_id);
CREATE UNIQUE INDEX finance_accounts_name_idx
	ON finance_accounts(workspace_id, lower(name))
	WHERE archived_at IS NULL;

-- 3.5 plans: recurring (anchored schedule) or fixed (one period, ends_on).
CREATE TABLE finance_plans (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	workspace_id UUID NOT NULL REFERENCES finance_workspaces(id) ON DELETE CASCADE,
	name TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 80),
	schedule_type TEXT NOT NULL CHECK (schedule_type IN ('recurring','fixed')),
	recurrence TEXT CHECK (recurrence IS NULL OR
		recurrence IN ('weekly','monthly','quarterly','semiannual','yearly')),
	starts_on DATE NOT NULL,
	ends_on DATE,
	currency CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
	budget_copy_mode TEXT NOT NULL DEFAULT 'none'
		CHECK (budget_copy_mode IN ('none','all','recurring_only')),
	status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','archived')),
	created_by UUID,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	CHECK (ends_on IS NULL OR ends_on >= starts_on),
	CHECK (schedule_type <> 'fixed' OR (ends_on IS NOT NULL AND ends_on >= starts_on)),
	CHECK (schedule_type <> 'fixed' OR recurrence IS NULL),
	CHECK (schedule_type <> 'recurring' OR recurrence IS NOT NULL)
);
CREATE INDEX finance_plans_workspace_idx ON finance_plans(workspace_id, status);
CREATE INDEX finance_plans_tick_idx
	ON finance_plans(status, schedule_type, starts_on);

-- 3.6 periods: one per plan start; status (past|current|upcoming) is
-- computed from today, never stored. Planned income is a period field.
CREATE TABLE finance_plan_periods (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	plan_id UUID NOT NULL REFERENCES finance_plans(id) ON DELETE CASCADE,
	starts_on DATE NOT NULL,
	ends_on DATE NOT NULL,
	planned_income_minor BIGINT NOT NULL DEFAULT 0 CHECK (planned_income_minor >= 0),
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	CHECK (ends_on >= starts_on)
);
CREATE UNIQUE INDEX finance_plan_periods_start_idx
	ON finance_plan_periods(plan_id, starts_on);

-- 3.7 categories are PLAN-SPECIFIC: they are created with the plan and
-- cannot be shared across plans. `recurring` is the copy flag.
CREATE TABLE finance_categories (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	plan_id UUID NOT NULL REFERENCES finance_plans(id) ON DELETE CASCADE,
	name TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 60),
	icon TEXT NOT NULL DEFAULT '',
	color TEXT NOT NULL DEFAULT '',
	recurring BOOLEAN NOT NULL DEFAULT true,
	sort_order INTEGER NOT NULL DEFAULT 0,
	archived_at TIMESTAMPTZ,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX finance_categories_name_idx
	ON finance_categories(plan_id, lower(name))
	WHERE archived_at IS NULL;

-- 3.8 budget lines: independent versioned resources. An expense line points
-- at a plan category; debt/card lines point at the liability account.
-- Savings commitments are derived from contributions, not stored here.
CREATE TABLE finance_budget_lines (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	period_id UUID NOT NULL REFERENCES finance_plan_periods(id) ON DELETE CASCADE,
	kind TEXT NOT NULL CHECK (kind IN ('expense','debt_payment','card_reserve')),
	category_id UUID REFERENCES finance_categories(id) ON DELETE CASCADE,
	account_id UUID REFERENCES finance_accounts(id) ON DELETE CASCADE,
	amount_minor BIGINT NOT NULL DEFAULT 0 CHECK (amount_minor >= 0),
	recurring BOOLEAN NOT NULL DEFAULT true,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	CHECK (
		(kind = 'expense' AND category_id IS NOT NULL AND account_id IS NULL)
		OR
		(kind IN ('debt_payment','card_reserve') AND account_id IS NOT NULL AND category_id IS NULL)
	)
);
CREATE UNIQUE INDEX finance_budget_lines_category_idx
	ON finance_budget_lines(period_id, category_id)
	WHERE kind = 'expense';
CREATE UNIQUE INDEX finance_budget_lines_account_idx
	ON finance_budget_lines(period_id, account_id, kind)
	WHERE kind <> 'expense';

-- 3.9 expenses: one basket purchase, always inside a plan period. The
-- period is derived from occurred_on by the service; client_id is the
-- create-idempotency key.
CREATE TABLE finance_expenses (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	workspace_id UUID NOT NULL REFERENCES finance_workspaces(id) ON DELETE CASCADE,
	plan_id UUID NOT NULL REFERENCES finance_plans(id) ON DELETE CASCADE,
	period_id UUID NOT NULL REFERENCES finance_plan_periods(id) ON DELETE CASCADE,
	account_id UUID NOT NULL REFERENCES finance_accounts(id) ON DELETE CASCADE,
	primary_category_id UUID NOT NULL REFERENCES finance_categories(id) ON DELETE CASCADE,
	description TEXT NOT NULL CHECK (char_length(btrim(description)) BETWEEN 1 AND 200),
	total_minor BIGINT NOT NULL CHECK (total_minor >= 0),
	currency CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
	occurred_on DATE NOT NULL,
	client_id UUID,
	created_by UUID,
	deleted_at TIMESTAMPTZ,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX finance_expenses_workspace_idx
	ON finance_expenses(workspace_id, occurred_on DESC, id DESC)
	WHERE deleted_at IS NULL;
CREATE INDEX finance_expenses_period_idx
	ON finance_expenses(plan_id, period_id, occurred_on DESC, id DESC)
	WHERE deleted_at IS NULL;
CREATE INDEX finance_expenses_account_idx
	ON finance_expenses(account_id, occurred_on);
CREATE INDEX finance_expenses_category_idx
	ON finance_expenses(primary_category_id);
CREATE UNIQUE INDEX finance_expenses_client_idx
	ON finance_expenses(workspace_id, client_id)
	WHERE client_id IS NOT NULL;

-- 3.10 basket items: each item may carry a DIFFERENT plan category, but
-- every category must belong to the expense's plan (service invariant).
CREATE TABLE finance_expense_items (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	expense_id UUID NOT NULL REFERENCES finance_expenses(id) ON DELETE CASCADE,
	category_id UUID NOT NULL REFERENCES finance_categories(id) ON DELETE CASCADE,
	name TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 200),
	barcode TEXT,
	quantity NUMERIC(12,3) NOT NULL DEFAULT 1 CHECK (quantity > 0),
	unit_price_minor BIGINT NOT NULL CHECK (unit_price_minor >= 0),
	amount_minor BIGINT NOT NULL CHECK (amount_minor >= 0),
	sort_order INTEGER NOT NULL DEFAULT 0,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX finance_expense_items_expense_idx ON finance_expense_items(expense_id);
CREATE INDEX finance_expense_items_category_idx ON finance_expense_items(category_id);

-- 3.11 ledger: the signed truth behind every balance. amount_minor > 0
-- increases the account, < 0 decreases it. A transfer writes a paired
-- entry on each account sharing transfer_id in one transaction. A
-- zero-total expense (every item free) writes NO ledger entry: the ledger
-- contract forbids a zero amount and the balance is unchanged; the expense
-- row still exists for history.
CREATE TABLE finance_ledger_entries (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	workspace_id UUID NOT NULL REFERENCES finance_workspaces(id) ON DELETE CASCADE,
	account_id UUID NOT NULL REFERENCES finance_accounts(id) ON DELETE CASCADE,
	kind TEXT NOT NULL CHECK (kind IN ('expense','income','transfer','debt_payment','interest')),
	amount_minor BIGINT NOT NULL CHECK (amount_minor <> 0),
	currency CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
	occurred_on DATE NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	expense_id UUID REFERENCES finance_expenses(id) ON DELETE SET NULL,
	plan_id UUID REFERENCES finance_plans(id) ON DELETE SET NULL,
	contribution_id UUID,
	transfer_id UUID,
	counter_account_id UUID,
	client_id UUID,
	created_by UUID,
	deleted_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX finance_ledger_workspace_idx
	ON finance_ledger_entries(workspace_id, occurred_on DESC, id DESC)
	WHERE deleted_at IS NULL;
CREATE INDEX finance_ledger_account_idx
	ON finance_ledger_entries(account_id, occurred_on, id);
CREATE INDEX finance_ledger_expense_idx ON finance_ledger_entries(expense_id);
CREATE INDEX finance_ledger_contribution_idx ON finance_ledger_entries(contribution_id);
CREATE INDEX finance_ledger_transfer_idx ON finance_ledger_entries(transfer_id);
CREATE UNIQUE INDEX finance_ledger_client_idx
	ON finance_ledger_entries(workspace_id, client_id)
	WHERE client_id IS NOT NULL;

-- 3.12 plan links: the contribution engine. plan_funding targets a plan
-- (restricted envelope or transfer); workspace_contribution targets the
-- target workspace's operating account and is never plan income.
CREATE TABLE finance_plan_links (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	purpose TEXT NOT NULL CHECK (purpose IN ('plan_funding','workspace_contribution')),
	source_plan_id UUID NOT NULL REFERENCES finance_plans(id) ON DELETE CASCADE,
	target_plan_id UUID REFERENCES finance_plans(id) ON DELETE CASCADE,
	target_workspace_id UUID NOT NULL REFERENCES finance_workspaces(id) ON DELETE CASCADE,
	source_account_id UUID REFERENCES finance_accounts(id) ON DELETE CASCADE,
	target_account_id UUID REFERENCES finance_accounts(id) ON DELETE CASCADE,
	amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
	currency CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
	cadence TEXT NOT NULL CHECK (cadence IN ('one_off','weekly','monthly','quarterly','semiannual','yearly')),
	mode TEXT NOT NULL CHECK (mode IN ('envelope','transfer')),
	anonymous BOOLEAN NOT NULL DEFAULT false,
	auto_confirm BOOLEAN NOT NULL DEFAULT false,
	starts_on DATE NOT NULL,
	ends_on DATE,
	status TEXT NOT NULL DEFAULT 'active'
		CHECK (status IN ('active','paused','completed','unlinked')),
	created_by UUID,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	CHECK (ends_on IS NULL OR ends_on >= starts_on),
	CHECK (purpose <> 'plan_funding' OR target_plan_id IS NOT NULL),
	CHECK (purpose <> 'workspace_contribution' OR target_plan_id IS NULL),
	CHECK (purpose <> 'workspace_contribution' OR target_account_id IS NOT NULL),
	CHECK (purpose <> 'workspace_contribution' OR mode = 'transfer'),
	CHECK (mode <> 'transfer' OR (source_account_id IS NOT NULL AND target_account_id IS NOT NULL))
);
CREATE INDEX finance_plan_links_source_idx ON finance_plan_links(source_plan_id);
CREATE INDEX finance_plan_links_target_idx ON finance_plan_links(target_plan_id);
CREATE INDEX finance_plan_links_workspace_idx
	ON finance_plan_links(target_workspace_id, status);
-- one live link per (source plan, target plan|workspace, purpose, cadence):
-- rollups cannot double-count when the same commitment is created twice.
CREATE UNIQUE INDEX finance_plan_links_live_idx
	ON finance_plan_links(source_plan_id,
		COALESCE(target_plan_id, target_workspace_id), purpose, cadence)
	WHERE status = 'active';

-- 3.13 contributions: one installment of a link. Unique (link_id, due_on)
-- makes period generation and the daily tick idempotent.
CREATE TABLE finance_contributions (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	link_id UUID NOT NULL REFERENCES finance_plan_links(id) ON DELETE CASCADE,
	source_period_id UUID NOT NULL REFERENCES finance_plan_periods(id) ON DELETE CASCADE,
	target_period_id UUID REFERENCES finance_plan_periods(id) ON DELETE SET NULL,
	due_on DATE NOT NULL,
	amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
	currency CHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
	fx_rate NUMERIC(18,8) CHECK (fx_rate IS NULL OR fx_rate > 0),
	status TEXT NOT NULL DEFAULT 'planned'
		CHECK (status IN ('planned','confirmed','skipped')),
	confirmed_at TIMESTAMPTZ,
	source_entry_id UUID,
	target_entry_id UUID,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX finance_contributions_due_idx
	ON finance_contributions(link_id, due_on);
CREATE INDEX finance_contributions_source_idx
	ON finance_contributions(source_period_id);
CREATE INDEX finance_contributions_target_idx
	ON finance_contributions(target_period_id);
CREATE INDEX finance_contributions_status_idx
	ON finance_contributions(status, due_on);
