package finance

import (
	"fmt"
	"time"
)

// A plan link is one standing funding commitment: a source plan funds a
// target plan (restricted) or a target workspace's operating account
// (unrestricted). Each cadence emits planned contributions; confirming one
// either writes a transfer pair or, in envelope mode, only moves the funded
// metric.
type PlanLink struct {
	ID                  string
	Purpose             string
	SourcePlanID        string
	SourceWorkspaceID   string
	TargetPlanID        *string
	TargetWorkspaceID   string
	SourceAccountID     *string
	TargetAccountID     *string
	AmountMinor         int64
	Currency            string
	Cadence             string
	Mode                string
	Anonymous           bool
	AutoConfirm         bool
	StartsOn            time.Time
	EndsOn              *time.Time
	Status              string
	CreatedBy           *string
	Version             int
	CreatedAt           time.Time
	UpdatedAt           time.Time
	SourcePlanName      string
	SourceWorkspaceName string
	TargetPlanName      *string
	TargetWorkspaceName string
	SourceAccountName   *string
	TargetAccountName   *string
}

// Contribution is one planned/confirmed/skipped instalment.
type Contribution struct {
	ID                string
	LinkID            string
	Purpose           string
	SourcePlanID      string
	SourceWorkspaceID string
	TargetPlanID      *string
	TargetWorkspaceID string
	SourcePeriodID    string
	TargetPeriodID    *string
	DueOn             time.Time
	AmountMinor       int64
	Currency          string
	Status            string
	ConfirmedAt       *time.Time
	SourceEntryID     *string
	TargetEntryID     *string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	SourcePlanName    string
	SourceWorkspace   string
	TargetPlanName    *string
	TargetWorkspace   string
	LinkMode          string
	LinkCadence       string
	LinkStatus        string
	Anonymous         bool
	CreatedBy         *string
	// SourceAccess is true when the caller is a member of the source
	// workspace; wire mapping uses it to decide anonymous visibility.
	SourceAccess bool
}

// ContributionPage is a keyset page.
type ContributionPage struct {
	Contributions []Contribution
	NextCursor    string
}

// LinkInput is the create wire after validation.
type LinkInput struct {
	Purpose         string
	SourcePlanID    string
	TargetPlanID    string
	TargetWorkspace string
	SourceAccountID string
	TargetAccountID string
	AmountMinor     int64
	Cadence         string
	Mode            string
	Anonymous       bool
	AutoConfirm     bool
	StartsOn        string
	EndsOn          string
}

// LinkPatch is a PATCH's presence.
type LinkPatch struct {
	AmountMinor *int64
	Anonymous   *bool
	AutoConfirm *bool
	Status      *string
}

// WorkspaceOverview is the M5 workspace rollup (analysis grows in M6).
type WorkspaceOverview struct {
	WorkspaceID   string
	WorkspaceName string
	Currency      string
	Timezone      string
	Month         string
	ExpectedMinor int64
	ActualMinor   int64
	ActiveLinks   int
	Plans         []PlanProgress
}

// PlanProgress is funded vs expected for a target plan (all periods).
type PlanProgress struct {
	PlanID        string
	Name          string
	Currency      string
	FundedMinor   int64
	ExpectedMinor int64
}

// The contribution vocabulary (Tech Spec §3.12/3.13).
const (
	LinkPlanFunding           = "plan_funding"
	LinkWorkspaceContribution = "workspace_contribution"

	LinkEnvelope = "envelope"
	LinkTransfer = "transfer"

	CadenceOneOff     = "one_off"
	CadenceWeekly     = "weekly"
	CadenceMonthly    = "monthly"
	CadenceQuarterly  = "quarterly"
	CadenceSemiannual = "semiannual"
	CadenceYearly     = "yearly"

	LinkActive    = "active"
	LinkPaused    = "paused"
	LinkCompleted = "completed"
	LinkUnlinked  = "unlinked"

	ContributionPlanned   = "planned"
	ContributionConfirmed = "confirmed"
	ContributionSkipped   = "skipped"
)

func validLinkPurpose(purpose string) bool {
	return purpose == LinkPlanFunding || purpose == LinkWorkspaceContribution
}

func validLinkCadence(cadence string) bool {
	switch cadence {
	case CadenceOneOff, CadenceWeekly, CadenceMonthly, CadenceQuarterly, CadenceSemiannual, CadenceYearly:
		return true
	default:
		return false
	}
}

func validLinkMode(mode string) bool {
	return mode == LinkEnvelope || mode == LinkTransfer
}

func validLinkStatus(status string) bool {
	switch status {
	case LinkActive, LinkPaused, LinkCompleted, LinkUnlinked:
		return true
	default:
		return false
	}
}

// maxDueDates bounds one generation pass. It matches the period generator's
// bound; exceeding it is an error, never a silent truncation.
const maxDueDates = 5000

// dueDates returns the cadence's due dates from starts_on through `through`,
// inclusive, capped by ends_on. The anchor is applied once per n so month-end
// clamping never drifts.
func dueDates(startsOn time.Time, cadence string, endsOn *time.Time, through time.Time) ([]time.Time, error) {
	start := dateOnly(startsOn)
	through = dateOnly(through)
	out := []time.Time{}
	for n := 0; ; n++ {
		var due time.Time
		switch cadence {
		case CadenceOneOff:
			if n > 0 {
				return out, nil
			}
			due = start
		case CadenceWeekly:
			due = start.AddDate(0, 0, 7*n)
		case CadenceMonthly:
			due = addMonths(start, n)
		case CadenceQuarterly:
			due = addMonths(start, 3*n)
		case CadenceSemiannual:
			due = addMonths(start, 6*n)
		case CadenceYearly:
			due = addMonths(start, 12*n)
		default:
			return nil, fmt.Errorf("%w: unknown link cadence %q", ErrInvalid, cadence)
		}
		if due.After(through) {
			return out, nil
		}
		if endsOn != nil && due.After(dateOnly(*endsOn)) {
			return out, nil
		}
		if n >= maxDueDates {
			return nil, fmt.Errorf("%w: cadence range exceeds the due-date bound", ErrInvalid)
		}
		out = append(out, due)
		if cadence == CadenceOneOff {
			return out, nil
		}
	}
}

func parseLinkDate(raw string) (time.Time, error) {
	return parsePlanDate(raw)
}

func normalizeLinkAmount(amount int64) (int64, error) {
	if amount <= 0 {
		return 0, fmt.Errorf("%w: a link amount must be positive", ErrInvalid)
	}
	return amount, nil
}
