package port

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
)

type WorkflowRepository interface {
	Create(ctx context.Context, w *domain.Workflow) error
	GetByID(ctx context.Context, tenantID, id uuid.UUID) (*domain.Workflow, error)
	GetByTemplateKey(ctx context.Context, tenantID uuid.UUID, templateKey string) (*domain.Workflow, error)
	List(ctx context.Context, tenantID uuid.UUID, filter WorkflowFilter) ([]*domain.Workflow, int64, error)
	UpdateActiveVersion(ctx context.Context, tenantID, workflowID uuid.UUID, versionID *uuid.UUID) error
	UpdateMetadata(ctx context.Context, tenantID, workflowID uuid.UUID, name, description string) error
	CountByTenant(ctx context.Context, tenantID uuid.UUID) (int64, error)
}

type WorkflowVersionRepository interface {
	Create(ctx context.Context, v *domain.WorkflowVersion) error
	GetByID(ctx context.Context, tenantID, id uuid.UUID) (*domain.WorkflowVersion, error)
	GetDraft(ctx context.Context, tenantID, workflowID uuid.UUID) (*domain.WorkflowVersion, error)
	ListByWorkflow(
		ctx context.Context,
		tenantID, workflowID uuid.UUID,
		page, limit int,
	) ([]*domain.WorkflowVersion, int64, error)
	UpdateDraft(ctx context.Context, v *domain.WorkflowVersion) error
	Publish(
		ctx context.Context,
		tenantID, versionID uuid.UUID,
		recordVersion int64,
		versionNumber int32,
		compiledPlanJSON, artifactHash string,
		moduleRefs []domain.ModuleRef,
	) error
	ListModuleUsages(ctx context.Context, tenantID, moduleID uuid.UUID) ([]*domain.ModuleUsage, error)
	ListDraftSources(ctx context.Context, tenantID uuid.UUID) ([]*domain.DraftSource, error)
	Archive(ctx context.Context, tenantID, versionID uuid.UUID) error
	DeleteDraft(ctx context.Context, tenantID, versionID uuid.UUID) error
	SetInvalid(ctx context.Context, tenantID, versionID uuid.UUID, errorsJSON string) error
	NextVersionNumber(ctx context.Context, tenantID, workflowID uuid.UUID) (int32, error)
}

type AssigneeRepository interface {
	BulkInsert(
		ctx context.Context,
		tenantID, versionID uuid.UUID,
		assignees []*domain.NodeAssignee,
	) error
	ListByUser(ctx context.Context, tenantID, userID uuid.UUID) ([]*domain.NodeAssignee, error)
	DeleteByVersion(ctx context.Context, tenantID, versionID uuid.UUID) error
}

type ConnectorAliasRepository interface {
	ListRest(ctx context.Context) ([]domain.ConnectorRestAlias, error)
	UpsertRest(ctx context.Context, a domain.ConnectorRestAlias) error
	DeleteRest(ctx context.Context, alias string) (bool, error)
}

type ModuleFilter struct {
	Scope  *domain.CatalogScope
	Search *string
	Page   int
	Limit  int
}

type ModuleRepository interface {
	Create(ctx context.Context, m *domain.Module) error
	GetByID(ctx context.Context, callerTenantID, id uuid.UUID) (*domain.Module, error)
	List(ctx context.Context, callerTenantID uuid.UUID, filter ModuleFilter) ([]*domain.Module, int64, error)
	UpdateActiveVersion(ctx context.Context, moduleID uuid.UUID, versionID *uuid.UUID) error
	LockProcessID(ctx context.Context, processID string) error
	ProcessIDInUse(ctx context.Context, callerTenantID *uuid.UUID, processID string) (bool, error)
}

type ModuleVersionRepository interface {
	Create(ctx context.Context, v *domain.ModuleVersion) error
	GetByID(ctx context.Context, callerTenantID, id uuid.UUID) (*domain.ModuleVersion, error)
	ListByModule(
		ctx context.Context,
		callerTenantID, moduleID uuid.UUID,
		page, limit int,
	) ([]*domain.ModuleVersion, int64, error)
	Publish(ctx context.Context, callerTenantID, versionID uuid.UUID, versionNumber int32) error
	Archive(ctx context.Context, callerTenantID, versionID uuid.UUID) error
	NextVersionNumber(ctx context.Context, moduleID uuid.UUID) (int32, error)
	Resolve(ctx context.Context, callerTenantID uuid.UUID, processID string, versionNumber int32) (*domain.ModuleVersion, error)
}

type StarterFilter struct {
	Scope    *domain.CatalogScope
	Category *string
	Search   *string
	Page     int
	Limit    int
}

type StarterTemplateRepository interface {
	Create(ctx context.Context, s *domain.StarterTemplate) error
	GetByID(ctx context.Context, callerTenantID, id uuid.UUID) (*domain.StarterTemplate, error)
	List(ctx context.Context, callerTenantID uuid.UUID, filter StarterFilter) ([]*domain.StarterTemplate, int64, error)
	Delete(ctx context.Context, callerTenantID, id uuid.UUID) error
}

type WorkflowFilter struct {
	Search      *string
	TemplateKey *string
	IsValid     *bool
	HasDraft    *bool
	Archived    *bool
	Page        int
	Limit       int
}
