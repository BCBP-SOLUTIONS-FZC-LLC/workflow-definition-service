package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port"
)

type createWorkflowReq struct {
	Key         string `json:"key"      binding:"required"`
	Name        string `json:"name"     binding:"required"`
	Description string `json:"description"`
	BPMNXML     string `json:"bpmn_xml" binding:"required"`
}

type workflowResp struct {
	ID                  uuid.UUID  `json:"id"`
	Key                 string     `json:"key"`
	Name                string     `json:"name"`
	Description         string     `json:"description"`
	ActiveVersionID     *uuid.UUID `json:"active_version_id,omitempty"`
	ActiveVersionNumber *int32     `json:"active_version_number,omitempty"`
	HasDraft            bool       `json:"has_draft"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

type getWorkflowResp struct {
	workflowResp
	Versions []versionSummary `json:"versions"`
}

type versionSummary struct {
	ID              uuid.UUID            `json:"id"`
	Status          domain.VersionStatus `json:"status"`
	VersionNumber   *int32               `json:"version_number,omitempty"`
	IsValid         bool                 `json:"is_valid"`
	CreatedByUserID uuid.UUID            `json:"created_by_user_id"`
	PublishedAt     *time.Time           `json:"published_at,omitempty"`
	CreatedAt       time.Time            `json:"created_at"`
}

func toWorkflowResp(w *domain.Workflow) workflowResp {
	return workflowResp{
		ID:                  w.ID,
		Key:                 w.TemplateKey,
		Name:                w.Name,
		Description:         w.Description,
		ActiveVersionID:     w.ActiveVersionID,
		ActiveVersionNumber: w.ActiveVersionNumber,
		HasDraft:            w.HasDraft,
		CreatedAt:           w.CreatedAt,
		UpdatedAt:           w.UpdatedAt,
	}
}

func toVersionSummary(v *domain.WorkflowVersion) versionSummary {
	return versionSummary{
		ID:              v.ID,
		Status:          v.Status,
		VersionNumber:   v.VersionNumber,
		IsValid:         v.IsValid,
		CreatedByUserID: v.CreatedByUserID,
		PublishedAt:     v.PublishedAt,
		CreatedAt:       v.CreatedAt,
	}
}

func (h *Handler) ListWorkflows(c *gin.Context) {
	tenantID, _, ok := mustCtx(c)
	if !ok {
		return
	}

	page, limit, ok := paginate(c)
	if !ok {
		return
	}
	filter := port.WorkflowFilter{Page: page, Limit: limit}

	if s := c.Query("search"); s != "" {
		filter.Search = &s
	}
	if k := c.Query("key"); k != "" {
		filter.TemplateKey = &k
	}
	var invalid []invalidParam
	filter.IsValid = queryBoolFilter(c, "is_valid", &invalid)
	filter.HasDraft = queryBoolFilter(c, "has_draft", &invalid)
	switch c.Query("status") {
	case "":
	case "active":
		archived := false
		filter.Archived = &archived
	case "archived":
		archived := true
		filter.Archived = &archived
	default:
		invalid = append(invalid, invalidParam{Name: "status", Reason: "must be active or archived"})
	}
	if len(invalid) > 0 {
		writeProblem(c, http.StatusBadRequest, CodeInvalidInput, "query parameters are invalid", invalid)
		return
	}

	workflows, total, err := h.workflows.List(c.Request.Context(), tenantID, filter)
	if err != nil {
		errResponse(c, err)
		return
	}

	resp := make([]workflowResp, len(workflows))
	for i, w := range workflows {
		resp[i] = toWorkflowResp(w)
	}
	c.JSON(http.StatusOK, gin.H{
		"workflows": resp,
		"pagination": gin.H{
			"total_count": total,
			"page":        page,
			"limit":       limit,
		},
	})
}

func queryBoolFilter(c *gin.Context, key string, invalid *[]invalidParam) *bool {
	var b bool
	switch c.Query(key) {
	case "":
		return nil
	case "true":
		b = true
	case "false":
		b = false
	default:
		*invalid = append(*invalid, invalidParam{Name: key, Reason: "must be true or false"})
		return nil
	}
	return &b
}

func (h *Handler) CreateWorkflow(c *gin.Context) {
	tenantID, userID, ok := mustAdminCtx(c)
	if !ok {
		return
	}

	var req createWorkflowReq
	if err := bindStrictJSON(c, &req); err != nil {
		h.bindErrResponse(c, err)
		return
	}

	if rejectInvalidText(c,
		lengthLimit{"key", req.Key, 255, true},
		lengthLimit{"name", req.Name, 255, true},
		lengthLimit{"description", req.Description, 2000, false},
	) {
		return
	}

	wf, version, err := h.workflows.Create(
		c.Request.Context(),
		tenantID, userID,
		req.Key, req.Name, req.Description, req.BPMNXML, c.GetHeader("x-plan"),
	)
	if err != nil {
		h.logForbiddenXML(c, err)
		errResponse(c, err)
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"workflow_id":    wf.ID,
		"version_id":     version.ID,
		"status":         version.Status,
		"version_number": version.VersionNumber,
		"message":        "Workflow created",
	})
}

func (h *Handler) GetWorkflow(c *gin.Context) {
	tenantID, _, ok := mustCtx(c)
	if !ok {
		return
	}

	workflowID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}

	h.writeWorkflow(c.Request.Context(), c, tenantID, workflowID)
}

func (h *Handler) GetInternalWorkflow(c *gin.Context) {
	workflowID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	ctx, tenantID, ok := internalTenantCtx(c)
	if !ok {
		return
	}
	h.writeWorkflow(ctx, c, tenantID, workflowID)
}

func (h *Handler) writeWorkflow(ctx context.Context, c *gin.Context, tenantID, workflowID uuid.UUID) {
	versionsLimit, ok := parseVersionsLimit(c)
	if !ok {
		return
	}

	wf, versions, err := h.workflows.Get(ctx, tenantID, workflowID, versionsLimit)
	if err != nil {
		errResponse(c, err)
		return
	}

	summaries := make([]versionSummary, len(versions))
	for i, v := range versions {
		summaries[i] = toVersionSummary(v)
	}
	c.JSON(http.StatusOK, getWorkflowResp{
		workflowResp: toWorkflowResp(wf),
		Versions:     summaries,
	})
}

func (h *Handler) ArchiveWorkflow(c *gin.Context) {
	tenantID, userID, ok := mustAdminCtx(c)
	if !ok {
		return
	}

	workflowID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}

	if err := h.workflows.Archive(c.Request.Context(), tenantID, userID, workflowID); err != nil {
		errResponse(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"workflow_id": workflowID,
		"status":      "ARCHIVED",
		"message":     "Workflow archived successfully",
	})
}
