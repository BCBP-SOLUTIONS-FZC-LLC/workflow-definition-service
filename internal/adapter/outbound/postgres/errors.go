package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/jackc/pgx/v5"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
)

const (
	constraintWorkflowTemplateKey      = "workflow_tenant_id_template_key_key"
	constraintWorkflowVersionDraft     = "idx_wv_single_draft"
	constraintWorkflowVersionWorkflow  = "workflow_version_workflow_id_tenant_id_fkey"
	constraintWorkflowVersionPublished = "uq_workflow_version_published"
	constraintModuleVersionDraft       = "idx_mv_single_draft"
	constraintModuleVersionPublished   = "uq_module_version_published"
	constraintModuleProcessIDTenant    = "uq_module_process_id_tenant"
	constraintModuleProcessIDGlobal    = "uq_module_process_id_global"
)

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	if pgcommon.IsUniqueViolation(err) {
		switch pgcommon.ConstraintName(err) {
		case constraintWorkflowTemplateKey:
			return domain.ErrDuplicateTemplateKey
		case constraintWorkflowVersionDraft:
			return domain.ErrDraftAlreadyExists
		case constraintWorkflowVersionPublished:
			return domain.ErrDraftConcurrency
		case constraintModuleVersionDraft:
			return domain.ErrDraftAlreadyExists
		case constraintModuleVersionPublished:
			return domain.ErrDraftConcurrency
		case constraintModuleProcessIDTenant, constraintModuleProcessIDGlobal:
			return domain.ErrModuleProcessIDTaken
		}
	}
	return asUnavailable(err)
}

func mapMissingParent(err error, constraint string) error {
	if pgcommon.IsForeignKeyViolation(err) && pgcommon.ConstraintName(err) == constraint {
		return domain.ErrNotFound
	}
	return mapErr(err)
}

func asUnavailable(err error) error {
	if err == nil || errors.Is(err, domain.ErrUpstreamUnavailable) || !isUnavailable(err) {
		return err
	}
	return fmt.Errorf("%w: %w", domain.ErrUpstreamUnavailable, err)
}

func asRetryExhausted(err error) error {
	if err == nil || errors.Is(err, domain.ErrUpstreamUnavailable) {
		return err
	}
	if !pgcommon.IsSerializationFailure(err) && !pgcommon.IsDeadlock(err) {
		return err
	}
	return fmt.Errorf("%w: %w", domain.ErrUpstreamUnavailable, err)
}

func isUnavailable(err error) bool {
	return pgcommon.IsUnavailable(err) ||
		pgcommon.IsQueryCanceled(err) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}
