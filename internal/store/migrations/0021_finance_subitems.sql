-- 0021_finance_subitems.sql — finance category sub-items, period budget
-- allocations, expense item links and plan targets (owner direction
-- 2026-11-29). New file only: 0020 is frozen.
--
-- The category-level finance_budget_lines.amount_minor remains the period
-- total. When a category has period sub-item allocations, the service keeps
-- that total equal to their sum; the row is a projection, not a second
-- source of truth. Expense item links are nullable so historical/free-text
-- baskets never break.

ALTER TABLE finance_plans
	ADD COLUMN target_minor BIGINT CHECK (target_minor IS NULL OR target_minor > 0),
	ADD COLUMN target_date DATE;

-- The reusable plan-level name catalog. Names are created from the budget
-- flow; category settings own only the parent category.
CREATE TABLE finance_category_items (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	category_id UUID NOT NULL REFERENCES finance_categories(id) ON DELETE CASCADE,
	name TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 80),
	sort_order INTEGER NOT NULL DEFAULT 0,
	archived_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX finance_category_items_category_idx
	ON finance_category_items(category_id);
CREATE UNIQUE INDEX finance_category_items_live_name_idx
	ON finance_category_items(category_id, lower(btrim(name)))
	WHERE archived_at IS NULL;

-- The period allocation: one row per period/category item. The service
-- syncs the parent budget line to sum(amount_minor) in the same transaction.
CREATE TABLE finance_budget_subitems (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	period_id UUID NOT NULL REFERENCES finance_plan_periods(id) ON DELETE CASCADE,
	category_id UUID NOT NULL REFERENCES finance_categories(id) ON DELETE CASCADE,
	category_item_id UUID NOT NULL REFERENCES finance_category_items(id) ON DELETE RESTRICT,
	amount_minor BIGINT NOT NULL DEFAULT 0 CHECK (amount_minor >= 0),
	sort_order INTEGER NOT NULL DEFAULT 0,
	version INTEGER NOT NULL DEFAULT 1,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX finance_budget_subitems_period_idx
	ON finance_budget_subitems(period_id, category_id);
CREATE UNIQUE INDEX finance_budget_subitems_unique_idx
	ON finance_budget_subitems(period_id, category_item_id);

-- Basket item detail. NULL is the legacy/free-text item; the name snapshot
-- stays on the item row.
ALTER TABLE finance_expense_items
	ADD COLUMN sub_item_id UUID REFERENCES finance_category_items(id) ON DELETE SET NULL;
CREATE INDEX finance_expense_items_subitem_idx
	ON finance_expense_items(sub_item_id);
