package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	pgdomain "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
)

type compiledPlanResp struct {
	WorkflowID    uuid.UUID       `json:"workflow_id"`
	VersionID     uuid.UUID       `json:"version_id"`
	VersionNumber *int32          `json:"version_number"`
	Status        string          `json:"status"`
	IsValid       bool            `json:"is_valid"`
	CompiledPlan  json.RawMessage `json:"compiled_plan"`
}

func toCompiledPlanResp(p *service.CompiledPlan) compiledPlanResp {
	r := compiledPlanResp{
		WorkflowID: p.WorkflowID, VersionID: p.VersionID, VersionNumber: p.VersionNumber,
		Status: string(p.Status), IsValid: p.IsValid,
	}
	if p.PlanJSON != nil {
		r.CompiledPlan = json.RawMessage(*p.PlanJSON)
	}
	return r
}

// internalTenantCtx takes the tenant of an internal read from its query and sets row-level security
// to it, since no gateway identity reaches the internal routes (LLD §3.4 "Tenant scope"). The request
// log takes its tenant_id from the context key set here.
func internalTenantCtx(c *gin.Context) (context.Context, uuid.UUID, bool) {
	tenantID, err := uuid.Parse(c.Query("tenant_id"))
	if err != nil {
		writeProblem(c, http.StatusBadRequest, CodeBadRequest, "tenant_id must be a UUID", nil)
		return nil, uuid.Nil, false
	}
	c.Set(gincommon.HeaderTenantID, tenantID.String())
	ctx := pgcommon.WithGUCSet(c.Request.Context(), pgdomain.GUCSet{TenantID: tenantID.String()})
	return ctx, tenantID, true
}

func (h *Handler) GetCompiledPlan(c *gin.Context) {
	versionID, ok := parseUUIDParam(c, "version_id")
	if !ok {
		return
	}
	ctx, tenantID, ok := internalTenantCtx(c)
	if !ok {
		return
	}
	p, err := h.compiledPlans.Get(ctx, tenantID, versionID)
	if err != nil {
		errResponse(c, err)
		return
	}
	c.JSON(http.StatusOK, toCompiledPlanResp(p))
}
