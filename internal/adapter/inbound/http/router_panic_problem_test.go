package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http/handler"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port/mocks"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
)

func TestRouter_APanicInARoute_IsA500ProblemWithoutThePanicText(t *testing.T) {
	const panicText = "secret panic detail"
	tenantID, workflowID := uuid.New(), uuid.New()
	versions := mocks.NewMockWorkflowVersionRepository(gomock.NewController(t))
	versions.EXPECT().GetDraft(gomock.Any(), tenantID, workflowID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (*domain.WorkflowVersion, error) { panic(panicText) })
	gin.SetMode(gin.TestMode)
	engine := NewRouter(RouterConfig{
		GinConfig: testGinConfig,
		AppEnv:    "test",
		Handler:   handler.New(handler.Services{Drafts: service.NewDraftService(service.DraftDeps{Versions: versions})}),
		DB:        fakeDBPinger{health: DBHealth{Healthy: true}},
		Cache:     fakePinger{},
	}).engine
	r := httptest.NewRequest(http.MethodGet, "/api/v1/workflows/"+workflowID.String()+"/draft", nil)
	r.Header.Set("x-tenant-id", tenantID.String())
	r.Header.Set("x-user-id", uuid.NewString())
	r.Header.Set("x-tenant-roles", "tenant_admin")
	w := httptest.NewRecorder()

	engine.ServeHTTP(w, r)

	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	require.True(t, problem.IsProblemContentType(w.Header().Get("Content-Type")))
	p, err := problem.Decode(w.Body)
	require.NoError(t, err)
	assert.Equal(t, "INTERNAL_ERROR", p.ErrorCode)
	assert.Equal(t, http.StatusInternalServerError, p.Status)
	assert.NotEmpty(t, p.TraceID)
	assert.NotContains(t, w.Body.String(), panicText)
}
