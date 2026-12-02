package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http/handler"
	httpmiddleware "github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http/middleware"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
)

func w8cRawReq(method, path, body, roles string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("x-tenant-id", testTenantID.String())
	r.Header.Set("x-user-id", testUserID.String())
	if roles != "" {
		r.Header.Set("x-tenant-roles", roles)
	}
	return r
}

func w8cAssertProblem(t *testing.T, w *httptest.ResponseRecorder, status int, wantType, wantCode, wantDetail, wantInstance string) map[string]any {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())
	assert.Equal(t, "application/problem+json", strings.Split(w.Header().Get("Content-Type"), ";")[0])
	prob := decodeProblem(t, w)
	assert.Equal(t, wantType, prob["type"])
	assert.Equal(t, float64(status), prob["status"])
	assert.Equal(t, wantCode, prob["errorCode"])
	assert.Equal(t, wantDetail, detailOf(prob))
	assert.Equal(t, wantInstance, prob["instance"])
	return prob
}

type w8cModuleCreateSpy struct {
	calls int
	fake  *fakeModuleSvc
}

func w8cNewModuleCreateSpy() *w8cModuleCreateSpy {
	spy := &w8cModuleCreateSpy{}
	spy.fake = &fakeModuleSvc{
		create: func(context.Context, uuid.UUID, uuid.UUID, service.CreateModuleReq) (*domain.Module, *domain.ModuleVersion, error) {
			spy.calls++
			return nil, nil, nil
		},
	}
	return spy
}

func TestCreateModule_BodyIsNotUsableJSON_Returns400BadRequestProblemNamingNoField(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantDetail string
		wantParams []map[string]any
	}{
		{"empty body", ``, "The request body is empty.", nil},
		{"whitespace only", " \n\t ", "The request body is empty.", nil},
		{"truncated JSON", `{"name": `, "The request body is not valid JSON.", nil},
		{"text that is not JSON", `zzq_not_json`, "The request body is not valid JSON.", nil},
		{"data after the JSON value", `{"name":"m","bpmn_xml":"<bpmn/>"} {}`, "The request body has data after the JSON value.", nil},
		{
			"a field of the wrong type",
			`{"name":123,"bpmn_xml":"<bpmn/>"}`,
			"",
			[]map[string]any{{"field": "name", "message": "must be a string"}},
		},
		{
			"a scope that is a number",
			`{"name":"m","scope":1,"bpmn_xml":"<bpmn/>"}`,
			"",
			[]map[string]any{{"field": "scope", "message": "must be a string"}},
		},
		{
			"a bpmn_xml that is an object",
			`{"name":"m","bpmn_xml":{"a":1}}`,
			"",
			[]map[string]any{{"field": "bpmn_xml", "message": "must be a string"}},
		},
		{
			"a description of the wrong type",
			`{"name":"m","description":["x"],"bpmn_xml":"<bpmn/>"}`,
			"",
			[]map[string]any{{"field": "description", "message": "must be a string"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spy := w8cNewModuleCreateSpy()
			log := &fakeLogger{}
			h := handler.New(handler.Services{Modules: spy.fake, Log: log})

			w := do(newRouter(h), w8cRawReq(http.MethodPost, "/api/v1/modules", tc.body, "tenant_admin"))

			prob := w8cAssertProblem(t, w, http.StatusBadRequest, wantProblemType("VALIDATION_FAILED"), "VALIDATION_FAILED", tc.wantDetail, "/api/v1/modules")
			if tc.wantParams == nil {
				assert.NotContains(t, prob, "validationErrors")
			} else {
				params, _ := prob["validationErrors"].([]any)
				require.Len(t, params, len(tc.wantParams))
				for i, want := range tc.wantParams {
					got := params[i].(map[string]any)
					assert.Equal(t, want["field"], got["field"])
					assert.Equal(t, want["message"], got["message"])
				}
			}
			assert.Zero(t, spy.calls, "a refused body never reaches the service")
		})
	}
}

func TestCreateModule_BodyOverTenMegabytes_Returns413PayloadTooLargeProblem(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	for _, mw := range gincommon.ProtectedMiddlewares(gincommon.Config{}) {
		r.Use(mw)
	}
	r.Use(httpmiddleware.RequireIdentity(nil))
	r.Use(httpmiddleware.LimitRequestBody())
	spy := w8cNewModuleCreateSpy()
	registerRoutes(r, newModuleHandler(spy.fake))
	big := `{"name":"m","bpmn_xml":"` + strings.Repeat("a", 10<<20+512) + `"}`

	w := do(r, w8cRawReq(http.MethodPost, "/api/v1/modules", big, "tenant_admin"))

	prob := w8cAssertProblem(t, w, http.StatusRequestEntityTooLarge, wantProblemType("PAYLOAD_TOO_LARGE"), "PAYLOAD_TOO_LARGE",
		"The request body is too large.", "/api/v1/modules")
	assert.NotContains(t, prob, "validationErrors")
	assert.Zero(t, spy.calls, "an oversized body never reaches the service")
}

func w8cDirectMountRouter(method, path string, fn gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	for _, mw := range gincommon.ProtectedMiddlewares(gincommon.Config{}) {
		r.Use(mw)
	}
	r.Use(httpmiddleware.RequireIdentity(nil))
	r.Handle(method, path, fn)
	return r
}

func TestAddModuleVersion_CallerWhoseOnlyRoleIsPlatformOperator_Returns403ForbiddenProblem(t *testing.T) {
	cases := []struct {
		name  string
		roles string
	}{
		{"platform operator alone", "platform_operator"},
		{"platform operator and a non-admin role", "platform_operator,zzq_member"},
	}
	mounts := []struct {
		name  string
		build func(h *handler.Handler) *gin.Engine
	}{
		{"through the route table", newRouter},
		{"handler mounted without the route guard", func(h *handler.Handler) *gin.Engine {
			return w8cDirectMountRouter(http.MethodPost, "/api/v1/modules/:id/versions", h.AddModuleVersion)
		}},
	}
	for _, mount := range mounts {
		for _, tc := range cases {
			t.Run(mount.name+"/"+tc.name, func(t *testing.T) {
				getCalls, addCalls := 0, 0
				h := newModuleHandler(&fakeModuleSvc{
					get: func(context.Context, uuid.UUID, uuid.UUID) (*domain.Module, *domain.ModuleVersion, error) {
						getCalls++
						return &domain.Module{ID: testWFID, Scope: domain.ScopeTenant}, nil, nil
					},
					addVersion: func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, service.AddModuleVersionReq) (*domain.ModuleVersion, error) {
						addCalls++
						return nil, nil
					},
				})
				path := "/api/v1/modules/" + testWFID.String() + "/versions"

				w := do(mount.build(h), w8cRawReq(http.MethodPost, path, `{"bpmn_xml":"<bpmn/>"}`, tc.roles))

				w8cAssertProblem(t, w, http.StatusForbidden, wantProblemType("FORBIDDEN"), "FORBIDDEN", "caller lacks tenant_admin/tenant_owner role", path)
				assert.Zero(t, getCalls, "the role check comes before the module lookup")
				assert.Zero(t, addCalls)
			})
		}
	}
}
