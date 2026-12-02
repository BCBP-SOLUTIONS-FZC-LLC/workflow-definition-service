package handler_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http/handler"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port/mocks"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
)

type sgDModuleGetRig struct {
	modules  *mocks.MockModuleRepository
	versions *mocks.MockModuleVersionRepository
	router   *gin.Engine
}

func sgDNewModuleGetRig(t *testing.T) *sgDModuleGetRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	rig := &sgDModuleGetRig{
		modules:  mocks.NewMockModuleRepository(ctrl),
		versions: mocks.NewMockModuleVersionRepository(ctrl),
	}
	svc := service.NewModuleService(service.ModuleDeps{Modules: rig.modules, Versions: rig.versions})
	rig.router = newRouter(handler.New(handler.Services{Modules: svc}))
	return rig
}

func (r *sgDModuleGetRig) get(path string) (*httptest.ResponseRecorder, map[string]any) {
	w := do(r.router, req(http.MethodGet, path, nil))
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w, body
}

func TestGetModule_PathIDIsNotAUUID_Returns400BadRequestWithoutALookup(t *testing.T) {
	t.Parallel()

	rig := sgDNewModuleGetRig(t)

	w, prob := rig.get("/api/v1/modules/not-a-uuid")

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Equal(t, "BAD_REQUEST", prob["errorCode"])
	assert.Equal(t, "invalid id: not a valid UUID", prob["detail"])
	assert.Equal(t, wantProblemType("BAD_REQUEST"), prob["type"])
	assert.Equal(t, "/api/v1/modules/not-a-uuid", prob["instance"])
	assert.NotContains(t, prob, "validationErrors")
	assert.NotContains(t, prob, "errors")
}

func TestGetModule_DatabaseFailures_MapToTheirProblems(t *testing.T) {
	t.Parallel()

	moduleID := uuid.New()
	activeID := uuid.New()
	cases := []struct {
		name         string
		moduleErr    error
		versionErr   error
		wantStatus   int
		wantCode     string
		wantDetail   string
		bodyMustLack []string
	}{
		{
			name:         "module query hits an outage",
			moduleErr:    fmt.Errorf("get module: %w", domain.ErrUpstreamUnavailable),
			wantStatus:   http.StatusServiceUnavailable,
			wantCode:     "UPSTREAM_UNAVAILABLE",
			wantDetail:   "an upstream dependency is temporarily unavailable",
			bodyMustLack: []string{"get module"},
		},
		{
			name:         "module query fails with an unclassified error",
			moduleErr:    errors.New("pq: deadlock detected on workflow_module"),
			wantStatus:   http.StatusInternalServerError,
			wantCode:     "INTERNAL_ERROR",
			wantDetail:   "",
			bodyMustLack: []string{"deadlock", "workflow_module", "pq:"},
		},
		{
			name:         "active version query hits an outage after the module loaded",
			versionErr:   fmt.Errorf("lookup: %w", domain.ErrUpstreamUnavailable),
			wantStatus:   http.StatusServiceUnavailable,
			wantCode:     "UPSTREAM_UNAVAILABLE",
			wantDetail:   "an upstream dependency is temporarily unavailable",
			bodyMustLack: []string{"get active module version", "lookup", "process_id", "active_version", "\"name\""},
		},
		{
			name:         "active version query fails with an unclassified error",
			versionErr:   errors.New("pq: could not serialize access on workflow_module_version"),
			wantStatus:   http.StatusInternalServerError,
			wantCode:     "INTERNAL_ERROR",
			wantDetail:   "",
			bodyMustLack: []string{"serialize", "workflow_module_version", "process_id", "active_version"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := sgDNewModuleGetRig(t)
			if tc.moduleErr != nil {
				rig.modules.EXPECT().GetByID(gomock.Any(), testTenantID, moduleID).Return(nil, tc.moduleErr)
			} else {
				rig.modules.EXPECT().GetByID(gomock.Any(), testTenantID, moduleID).
					Return(&domain.Module{ID: moduleID, Name: "Hidden Name", ProcessID: "Process_Hidden", Scope: domain.ScopeGlobal, ActiveVersionID: &activeID}, nil)
				rig.versions.EXPECT().GetByID(gomock.Any(), testTenantID, activeID).Return(nil, tc.versionErr)
			}

			w, prob := rig.get("/api/v1/modules/" + moduleID.String())
			raw := w.Body.String()

			require.Equal(t, tc.wantStatus, w.Code, raw)
			assert.Equal(t, tc.wantCode, prob["errorCode"])
			assert.Equal(t, tc.wantDetail, detailOf(prob))
			assert.Equal(t, "/api/v1/modules/"+moduleID.String(), prob["instance"])
			assert.NotContains(t, raw, "Hidden Name")
			for _, absent := range tc.bodyMustLack {
				assert.False(t, strings.Contains(raw, absent), "body leaks %q: %s", absent, raw)
			}
			cause := tc.moduleErr
			if cause == nil {
				cause = tc.versionErr
			}
			requireOneAttachedCause(t, w, cause.Error())
		})
	}
}
