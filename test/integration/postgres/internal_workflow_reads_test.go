//go:build integration

package postgres_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http/handler"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/test/fixtures"
)

// The pool's role is subject to row-level security and takes its tenant from the context, as in production: a handler
// that did not set it would find no row even for the owner.
func TestInternalWorkflowReads_OwnerReadsAndAnotherTenantGets404(t *testing.T) {
	superPool, dsn := fixtures.NewTestPoolAndDSN(t)
	owner, other := uuid.New(), uuid.New()
	wf, version := sgDPublishedWithPlan(t, superPool, owner)
	pool := fixtures.NewContextGUCRolePool(t, dsn)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	httpadapter.RegisterInternalRoutes(r.Group("/api/v1/internal"), handler.New(handler.Services{
		Workflows: service.NewWorkflowService(service.WorkflowDeps{
			Workflows: postgres.NewWorkflowRepo(pool), Versions: postgres.NewWorkflowVersionRepo(pool),
		}),
		Versions: sgDNodesService(pool),
	}))
	workflowPath := "/api/v1/internal/workflows/" + wf.ID.String()

	for name, read := range map[string]struct{ path, holds string }{
		"workflow": {workflowPath, version.ID.String()},
		"nodes":    {workflowPath + "/versions/" + version.ID.String() + "/nodes", `"node_key":"Eng/T1"`},
	} {
		t.Run(name, func(t *testing.T) {
			get := func(tenant uuid.UUID) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, read.path+"?tenant_id="+tenant.String(), nil))
				return w
			}

			own := get(owner)
			require.Equal(t, http.StatusOK, own.Code, own.Body.String())
			assert.Contains(t, own.Body.String(), read.holds)

			cross := get(other)
			require.Equal(t, http.StatusNotFound, cross.Code, cross.Body.String())
			assert.Contains(t, cross.Body.String(), `"errorCode":"NOT_FOUND"`)
			assert.NotContains(t, cross.Body.String(), read.holds)
		})
	}
}
