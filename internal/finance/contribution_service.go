package finance

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kanatabi/lumen/internal/scopes"
)

// CreateLink validates a source plan's funding commitment against both
// workspaces and generates the first planned contributions.
func (s *Service) CreateLink(ctx context.Context, principal Principal, sourcePlanID string, input LinkInput) (PlanLink, error) {
	if err := s.storeReady(); err != nil {
		return PlanLink{}, err
	}
	if err := s.requireContributionWrite(principal); err != nil {
		return PlanLink{}, err
	}
	source, err := s.store.GetPlan(ctx, sourcePlanID, principal.ID)
	if err != nil {
		return PlanLink{}, err
	}
	if !validLinkPurpose(input.Purpose) {
		return PlanLink{}, fmt.Errorf("%w: unknown link purpose %q", ErrInvalid, input.Purpose)
	}
	if !validLinkCadence(input.Cadence) {
		return PlanLink{}, fmt.Errorf("%w: unknown link cadence %q", ErrInvalid, input.Cadence)
	}
	if !validLinkMode(input.Mode) {
		return PlanLink{}, fmt.Errorf("%w: unknown link mode %q", ErrInvalid, input.Mode)
	}
	amount, err := normalizeLinkAmount(input.AmountMinor)
	if err != nil {
		return PlanLink{}, err
	}
	startsOn, err := parseLinkDate(input.StartsOn)
	if err != nil {
		return PlanLink{}, err
	}
	if startsOn.Before(source.StartsOn) || (source.EndsOn != nil && startsOn.After(*source.EndsOn)) {
		return PlanLink{}, fmt.Errorf("%w: startsOn is outside the source plan", ErrInvalid)
	}
	if strings.TrimSpace(input.EndsOn) != "" {
		parsed, err := parseLinkDate(input.EndsOn)
		if err != nil {
			return PlanLink{}, err
		}
		if parsed.Before(startsOn) {
			return PlanLink{}, fmt.Errorf("%w: endsOn must not be before startsOn", ErrInvalid)
		}
	}

	sourceWorkspace, err := s.store.GetWorkspace(ctx, source.WorkspaceID, principal.ID)
	if err != nil {
		return PlanLink{}, err
	}
	validated := input
	validated.AmountMinor = amount
	validated.SourcePlanID = source.ID

	var targetWorkspaceID, currency string
	switch input.Purpose {
	case LinkPlanFunding:
		if strings.TrimSpace(input.TargetPlanID) == "" {
			return PlanLink{}, fmt.Errorf("%w: plan funding needs a target plan", ErrInvalid)
		}
		target, err := s.store.GetPlan(ctx, input.TargetPlanID, principal.ID)
		if err != nil {
			return PlanLink{}, err
		}
		if target.ID == source.ID {
			return PlanLink{}, fmt.Errorf("%w: a plan cannot fund itself", ErrInvalid)
		}
		if target.EndsOn != nil && startsOn.After(*target.EndsOn) {
			return PlanLink{}, fmt.Errorf("%w: the link starts after the target plan ends", ErrInvalid)
		}
		targetWorkspaceID = target.WorkspaceID
		currency = source.Currency
		if target.Currency != currency {
			return PlanLink{}, fmt.Errorf("%w: MVP links require the same currency", ErrInvalid)
		}
		validated.TargetPlanID = target.ID
		validated.TargetWorkspace = targetWorkspaceID
	case LinkWorkspaceContribution:
		if strings.TrimSpace(input.TargetWorkspace) == "" {
			return PlanLink{}, fmt.Errorf("%w: a workspace contribution needs a target workspace", ErrInvalid)
		}
		target, err := s.store.GetWorkspace(ctx, input.TargetWorkspace, principal.ID)
		if err != nil {
			return PlanLink{}, err
		}
		targetWorkspaceID = target.ID
		currency = source.Currency
		if target.DefaultCurrency != currency {
			return PlanLink{}, fmt.Errorf("%w: MVP links require the same currency", ErrInvalid)
		}
		validated.TargetPlanID = ""
		validated.TargetWorkspace = target.ID
		if input.Mode != LinkTransfer {
			return PlanLink{}, fmt.Errorf("%w: a workspace contribution requires transfer mode", ErrInvalid)
		}
	}

	if input.Mode == LinkEnvelope {
		if strings.TrimSpace(input.SourceAccountID) != "" || strings.TrimSpace(input.TargetAccountID) != "" {
			return PlanLink{}, fmt.Errorf("%w: envelope links carry no accounts", ErrInvalid)
		}
		validated.SourceAccountID = ""
		validated.TargetAccountID = ""
	} else {
		if strings.TrimSpace(input.SourceAccountID) == "" || strings.TrimSpace(input.TargetAccountID) == "" {
			return PlanLink{}, fmt.Errorf("%w: transfer links need both accounts", ErrInvalid)
		}
		sourceAccount, err := s.store.GetAccount(ctx, input.SourceAccountID, principal.ID)
		if err != nil {
			return PlanLink{}, err
		}
		if sourceAccount.WorkspaceID != source.WorkspaceID || liabilityAccount(sourceAccount.Type) {
			return PlanLink{}, fmt.Errorf("%w: the source account must be a source-workspace asset", ErrInvalid)
		}
		targetAccount, err := s.store.GetAccount(ctx, input.TargetAccountID, principal.ID)
		if err != nil {
			return PlanLink{}, err
		}
		if targetAccount.WorkspaceID != targetWorkspaceID || liabilityAccount(targetAccount.Type) {
			return PlanLink{}, fmt.Errorf("%w: the target account must be a target-workspace asset", ErrInvalid)
		}
		if sourceAccount.Currency != currency || targetAccount.Currency != currency {
			return PlanLink{}, fmt.Errorf("%w: MVP links require the same currency", ErrInvalid)
		}
		validated.SourceAccountID = sourceAccount.ID
		validated.TargetAccountID = targetAccount.ID
	}

	through := startsOn
	today := TodayIn(sourceWorkspace.Timezone, time.Now())
	if today.After(through) {
		through = today
	}
	// Create/validate the periods before the link row exists, so a bad date
	// cannot leave a live link with no envelope. The link insert and its first
	// contribution generation then share ONE store transaction (CreateLink),
	// so a generation failure rolls the link back too.
	if _, err := s.store.EnsurePeriods(ctx, source.ID, through); err != nil {
		return PlanLink{}, err
	}
	if validated.TargetPlanID != "" {
		if _, err := s.store.EnsurePeriods(ctx, validated.TargetPlanID, through); err != nil {
			return PlanLink{}, err
		}
	}
	link, err := s.store.CreateLink(ctx, principal.ID, validated, currency)
	if err != nil {
		return PlanLink{}, err
	}
	return link, nil
}

func (s *Service) ListLinks(ctx context.Context, principal Principal, planID string) ([]PlanLink, error) {
	if err := s.storeReady(); err != nil {
		return nil, err
	}
	if _, err := s.store.GetPlan(ctx, planID, principal.ID); err != nil {
		return nil, err
	}
	return s.store.ListLinks(ctx, planID, principal.ID)
}

func (s *Service) UpdateLink(ctx context.Context, principal Principal, linkID string, patch LinkPatch, expectedVersion int) (PlanLink, error) {
	if err := s.storeReady(); err != nil {
		return PlanLink{}, err
	}
	if err := s.requireContributionWrite(principal); err != nil {
		return PlanLink{}, err
	}
	if expectedVersion <= 0 {
		return PlanLink{}, fmt.Errorf("%w: expectedVersion (or If-Match) is required", ErrInvalid)
	}
	if patch.AmountMinor != nil {
		amount, err := normalizeLinkAmount(*patch.AmountMinor)
		if err != nil {
			return PlanLink{}, err
		}
		patch.AmountMinor = &amount
	}
	if patch.Status != nil && *patch.Status != LinkActive && *patch.Status != LinkPaused &&
		*patch.Status != LinkCompleted {
		return PlanLink{}, fmt.Errorf("%w: status must be active, paused or completed", ErrInvalid)
	}
	link, err := s.store.UpdateLink(ctx, linkID, principal.ID, patch, expectedVersion)
	if err != nil {
		return PlanLink{}, err
	}
	if link.Status == LinkActive {
		source, err := s.store.GetPlan(ctx, link.SourcePlanID, principal.ID)
		if err != nil {
			return PlanLink{}, err
		}
		workspace, err := s.store.GetWorkspace(ctx, source.WorkspaceID, principal.ID)
		if err != nil {
			return PlanLink{}, err
		}
		if _, err := s.store.EnsurePeriods(ctx, source.ID, TodayIn(workspace.Timezone, time.Now())); err != nil {
			return PlanLink{}, err
		}
	}
	return s.store.GetLink(ctx, link.ID, principal.ID)
}

func (s *Service) Unlink(ctx context.Context, principal Principal, linkID string) (PlanLink, error) {
	if err := s.storeReady(); err != nil {
		return PlanLink{}, err
	}
	if err := s.requireContributionWrite(principal); err != nil {
		return PlanLink{}, err
	}
	return s.store.UnlinkLink(ctx, linkID, principal.ID)
}

func (s *Service) ListContributions(ctx context.Context, principal Principal, workspaceID, planID, linkID, status, periodID, from, to, role, cursor string, limit int) (ContributionPage, error) {
	if err := s.storeReady(); err != nil {
		return ContributionPage{}, err
	}
	if _, err := s.store.GetWorkspace(ctx, workspaceID, principal.ID); err != nil {
		return ContributionPage{}, err
	}
	if status != "" && status != ContributionPlanned && status != ContributionConfirmed && status != ContributionSkipped {
		return ContributionPage{}, fmt.Errorf("%w: unknown contribution status %q", ErrInvalid, status)
	}
	if role != "" && role != "source" && role != "target" && role != "all" {
		return ContributionPage{}, fmt.Errorf("%w: unknown contribution role %q", ErrInvalid, role)
	}
	if from != "" {
		if _, err := parsePlanDate(from); err != nil {
			return ContributionPage{}, err
		}
	}
	if to != "" {
		if _, err := parsePlanDate(to); err != nil {
			return ContributionPage{}, err
		}
	}
	return s.store.ListContributions(ctx, workspaceID, principal.ID, planID, linkID, status,
		periodID, from, to, role, cursor, limit)
}

func (s *Service) ConfirmContribution(ctx context.Context, principal Principal, contributionID string) (Contribution, error) {
	if err := s.storeReady(); err != nil {
		return Contribution{}, err
	}
	if err := s.requireContributionWrite(principal); err != nil {
		return Contribution{}, err
	}
	return s.store.ConfirmContribution(ctx, contributionID, principal.ID)
}

func (s *Service) SkipContribution(ctx context.Context, principal Principal, contributionID string) (Contribution, error) {
	if err := s.storeReady(); err != nil {
		return Contribution{}, err
	}
	if err := s.requireContributionWrite(principal); err != nil {
		return Contribution{}, err
	}
	return s.store.SkipContribution(ctx, contributionID, principal.ID)
}

func (s *Service) WorkspaceOverview(ctx context.Context, principal Principal, workspaceID string) (WorkspaceOverview, error) {
	if err := s.storeReady(); err != nil {
		return WorkspaceOverview{}, err
	}
	return s.store.WorkspaceOverview(ctx, workspaceID, principal.ID)
}

func (s *Service) requireContributionWrite(principal Principal) error {
	if !principal.HasScope(scopes.FinanceContributionWrite) {
		return ErrForbidden
	}
	return nil
}
