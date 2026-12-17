package contract_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http/handler"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/test/contract"
)

// internalReadCall is what a service read was asked for, with the tenant row-level security is set to.
type internalReadCall struct {
	tenant, securityTenant string
	versionsLimit          int
}

func securityTenant(ctx context.Context) string {
	set, _ := pgcommon.GUCSetFromContext(ctx)
	return set.TenantID
}

type tenantWorkflows struct {
	createFake
	owner    uuid.UUID
	workflow *domain.Workflow
	versions []*domain.WorkflowVersion
	calls    *[]internalReadCall
}

func (f tenantWorkflows) Get(ctx context.Context, tenantID, id uuid.UUID, limit int) (*domain.Workflow, []*domain.WorkflowVersion, error) {
	*f.calls = append(*f.calls, internalReadCall{tenantID.String(), securityTenant(ctx), limit})
	if tenantID != f.owner || id != f.workflow.ID {
		return nil, nil, domain.ErrNotFound
	}
	return f.workflow, f.versions, nil
}

type tenantVersions struct {
	versionFake
	owner uuid.UUID
	err   error
	calls *[]internalReadCall
}

func (f tenantVersions) Nodes(ctx context.Context, tenantID, workflowID, versionID uuid.UUID) (*service.VersionNodes, error) {
	*f.calls = append(*f.calls, internalReadCall{tenant: tenantID.String(), securityTenant: securityTenant(ctx)})
	if f.err != nil {
		return nil, f.err
	}
	if tenantID != f.owner || f.nodes.Version.WorkflowID != workflowID || f.nodes.Version.ID != versionID {
		return nil, domain.ErrNotFound
	}
	return f.nodes, nil
}

type internalReadFixture struct {
	owner     uuid.UUID
	workflow  *domain.Workflow
	versions  []*domain.WorkflowVersion
	nodes     *service.VersionNodes
	calls     []internalReadCall
	nodesFail error
}

func newInternalReadFixture() *internalReadFixture {
	number := int32(2)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	workflowID, versionID := uuid.New(), uuid.New()
	published := &domain.WorkflowVersion{
		ID: versionID, WorkflowID: workflowID, Status: domain.VersionStatusPublished, VersionNumber: &number, IsValid: true,
		CreatedByUserID: uuid.New(), CreatedAt: at, PublishedAt: &at,
	}
	return &internalReadFixture{
		owner: uuid.New(),
		workflow: &domain.Workflow{
			ID: workflowID, TemplateKey: "vendor-evaluation", Name: "Vendor evaluation", ActiveVersionID: &versionID,
			ActiveVersionNumber: &number, CreatedAt: at, UpdatedAt: at,
		},
		versions: []*domain.WorkflowVersion{published},
		nodes: &service.VersionNodes{Version: published, Nodes: []service.PlanNode{{
			Key: "Eng/Review_Task", NodeID: "Review_Task", Name: "Review", StageType: "review", Role: "reviewer",
			DepartmentID: "Eng", DepartmentLabel: "Engineering", IAMDepartmentID: uuid.NewString(),
			Extras: map[string]string{"tier": "review"}, Successors: []string{"Eng/Approve_Task"},
		}}},
	}
}

func (f *internalReadFixture) router(t *testing.T) http.Handler {
	t.Helper()
	return internalRouterWith(t, handler.Services{
		Workflows: tenantWorkflows{owner: f.owner, workflow: f.workflow, versions: f.versions, calls: &f.calls},
		Versions:  tenantVersions{versionFake: versionFake{nodes: f.nodes}, owner: f.owner, err: f.nodesFail, calls: &f.calls},
	})
}

func (f *internalReadFixture) workflowPath() string { return "/workflows/" + f.workflow.ID.String() }

func (f *internalReadFixture) nodesPath() string {
	return f.workflowPath() + "/versions/" + f.nodes.Version.ID.String() + "/nodes"
}

func systemGet(router http.Handler, target string) (*http.Request, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("x-user-id", "iam-system")
	req.Header.Set("x-tenant-roles", "iam-system")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return req, w
}

func TestInternalContract_WorkflowReadsAnswerThePublicBodies(t *testing.T) {
	f := newInternalReadFixture()
	router := f.router(t)
	spec := contract.Load(t, internalSpec)

	for name, path := range map[string]string{"workflow": f.workflowPath(), "nodes": f.nodesPath()} {
		t.Run(name, func(t *testing.T) {
			public := httptest.NewRequest(http.MethodGet, "/api/v1"+path, nil)
			public.Header.Set("x-tenant-id", f.owner.String())
			public.Header.Set("x-user-id", uuid.NewString())
			want := httptest.NewRecorder()
			router.ServeHTTP(want, public)
			require.Equal(t, http.StatusOK, want.Code, want.Body.String())

			req, got := systemGet(router, "/api/v1/internal"+path+"?tenant_id="+f.owner.String())

			require.Equal(t, http.StatusOK, got.Code, got.Body.String())
			assert.JSONEq(t, want.Body.String(), got.Body.String())
			spec.Request(t, req)
			spec.Response(t, req, got.Code, got.Header(), got.Body.Bytes())
			spec.Undeclared(t, req, got.Code, got.Body.Bytes())
		})
	}
}

func TestInternalContract_WorkflowReadsUseTheTenantOfTheQuery(t *testing.T) {
	for name, pathOf := range map[string]func(*internalReadFixture) string{
		"workflow": (*internalReadFixture).workflowPath, "nodes": (*internalReadFixture).nodesPath,
	} {
		t.Run(name, func(t *testing.T) {
			f := newInternalReadFixture()
			other := uuid.New()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal"+pathOf(f)+"?tenant_id="+other.String(), nil)
			req.Header.Set("x-user-id", "iam-system")
			req.Header.Set("x-tenant-roles", "iam-system")
			req.Header.Set("x-tenant-id", f.owner.String())
			w := httptest.NewRecorder()
			f.router(t).ServeHTTP(w, req)

			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			require.Len(t, f.calls, 1, "the read reached the service once")
			assert.Equal(t, other.String(), f.calls[0].tenant, "the query names the tenant, the header does not")
			assert.Equal(t, other.String(), f.calls[0].securityTenant, "row-level security is set to the same tenant")
		})
	}
}

// requestLog keeps the fields of each http_request entry.
type requestLog struct{ entries []map[string]any }

func (l *requestLog) record(msg string, fields map[string]any) {
	if msg == "http_request" {
		l.entries = append(l.entries, fields)
	}
}
func (l *requestLog) Debug(msg string, fields map[string]any) { l.record(msg, fields) }
func (l *requestLog) Info(msg string, fields map[string]any)  { l.record(msg, fields) }
func (l *requestLog) Warn(msg string, fields map[string]any)  { l.record(msg, fields) }
func (l *requestLog) Error(msg string, fields map[string]any) { l.record(msg, fields) }

func TestInternalContract_ReadsLogTheTenantTheyRead(t *testing.T) {
	f := newInternalReadFixture()
	for name, path := range map[string]string{
		"workflow": f.workflowPath(), "nodes": f.nodesPath(),
		"compiled plan": "/workflow-versions/" + f.nodes.Version.ID.String() + "/compiled-plan",
	} {
		t.Run(name, func(t *testing.T) {
			log := &requestLog{}
			router := internalRouterLogging(t, handler.Services{
				Workflows:     tenantWorkflows{owner: f.owner, workflow: f.workflow, versions: f.versions, calls: &f.calls},
				Versions:      tenantVersions{versionFake: versionFake{nodes: f.nodes}, owner: f.owner, calls: &f.calls},
				CompiledPlans: service.NewCompiledPlanService(service.CompiledPlanDeps{Versions: contractVersions{}}),
			}, log)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal"+path+"?tenant_id="+f.owner.String(), nil)
			req.Header.Set("x-user-id", "iam-system")
			req.Header.Set("x-tenant-roles", "iam-system")
			req.Header.Set("x-tenant-id", uuid.NewString())

			router.ServeHTTP(httptest.NewRecorder(), req)

			require.Len(t, log.entries, 1)
			assert.Equal(t, f.owner.String(), log.entries[0]["tenant_id"], "the tenant of the query, not of the header")
			assert.NotContains(t, log.entries[0], "claimed_tenant_id")
		})
	}
}

func TestInternalContract_WorkflowReadPassesTheVersionsLimit(t *testing.T) {
	f := newInternalReadFixture()

	_, w := systemGet(f.router(t), "/api/v1/internal"+f.workflowPath()+"?versions_limit=1&tenant_id="+f.owner.String())

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, f.calls, 1)
	assert.Equal(t, 1, f.calls[0].versionsLimit)
}

func TestInternalContract_WorkflowReadRefusals(t *testing.T) {
	spec := contract.Load(t, internalSpec)
	f := newInternalReadFixture()
	tenant := "?tenant_id=" + f.owner.String()
	badID := "/workflows/not-a-uuid"
	badVersion := f.workflowPath() + "/versions/not-a-uuid/nodes"

	for _, tc := range []struct {
		name, target, role, code string
		status                   int
	}{
		{"workflow: no tenant", f.workflowPath(), "iam-system", "BAD_REQUEST", http.StatusBadRequest},
		{"workflow: bad tenant", f.workflowPath() + "?tenant_id=nope", "iam-system", "BAD_REQUEST", http.StatusBadRequest},
		{"workflow: bad id", badID + tenant, "iam-system", "BAD_REQUEST", http.StatusBadRequest},
		{"workflow: versions limit out of range", f.workflowPath() + tenant + "&versions_limit=101", "iam-system", "INVALID_INPUT", http.StatusBadRequest},
		{"workflow: no caller identity", f.workflowPath() + tenant, "", "UNAUTHORIZED", http.StatusUnauthorized},
		{"workflow: a tenant administrator", f.workflowPath() + tenant, "tenant_admin", "UNAUTHORIZED", http.StatusUnauthorized},
		{"nodes: no tenant", f.nodesPath(), "iam-system", "BAD_REQUEST", http.StatusBadRequest},
		{"nodes: bad tenant", f.nodesPath() + "?tenant_id=nope", "iam-system", "BAD_REQUEST", http.StatusBadRequest},
		{"nodes: bad workflow id", badID + "/versions/" + uuid.NewString() + "/nodes" + tenant, "iam-system", "BAD_REQUEST", http.StatusBadRequest},
		{"nodes: bad version id", badVersion + tenant, "iam-system", "BAD_REQUEST", http.StatusBadRequest},
		{"nodes: no caller identity", f.nodesPath() + tenant, "", "UNAUTHORIZED", http.StatusUnauthorized},
		{"nodes: a tenant administrator", f.nodesPath() + tenant, "tenant_admin", "UNAUTHORIZED", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.calls = nil
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal"+tc.target, nil)
			if tc.role != "" {
				req.Header.Set("x-user-id", "someone")
				req.Header.Set("x-tenant-roles", tc.role)
			}
			w := httptest.NewRecorder()
			f.router(t).ServeHTTP(w, req)

			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), `"errorCode":"`+tc.code+`"`)
			assert.Empty(t, f.calls, "a refused request reads nothing")
			spec.Response(t, req, w.Code, w.Header(), w.Body.Bytes())
			spec.Undeclared(t, req, w.Code, w.Body.Bytes())
		})
	}
}

func TestInternalContract_NodesOfADraftAreRefused(t *testing.T) {
	f := newInternalReadFixture()
	f.nodesFail = domain.ErrVersionNotPublished

	req, w := systemGet(f.router(t), "/api/v1/internal"+f.nodesPath()+"?tenant_id="+f.owner.String())

	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"errorCode":"INVALID_VERSION_STATUS"`)
	spec := contract.Load(t, internalSpec)
	spec.Response(t, req, w.Code, w.Header(), w.Body.Bytes())
}
