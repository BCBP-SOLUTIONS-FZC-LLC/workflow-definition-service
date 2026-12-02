package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port"
)

type spyLogger struct {
	errors int
	warns  int
}

func (l *spyLogger) Info(string, map[string]any)      {}
func (l *spyLogger) Error(_ string, _ map[string]any) { l.errors++ }
func (l *spyLogger) Fatal(string, map[string]any)     {}
func (l *spyLogger) Warn(_ string, _ map[string]any)  { l.warns++ }
func (l *spyLogger) Debug(string, map[string]any)     {}

var _ port.Logger = (*spyLogger)(nil)

func init() {
	gin.SetMode(gin.TestMode)
}

func newTestCtx(path string) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	return c, w
}

func decodeProblem(t *testing.T, body []byte) *problem.Problem {
	t.Helper()
	p, err := problem.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("failed to decode problem: %v\nbody: %s", err, body)
	}
	return p
}

func decodeBPMNErrors(t *testing.T, p *problem.Problem) []bpmnError {
	t.Helper()
	var out []bpmnError
	if _, err := p.Extension("bpmnErrors", &out); err != nil {
		t.Fatalf("failed to decode bpmnErrors: %v", err)
	}
	return out
}

func TestErrResponse_StatusAndCode(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   ErrCode
	}{
		// 404
		{"ErrNotFound", domain.ErrNotFound, http.StatusNotFound, CodeNotFound},
		{"pgx.ErrNoRows", pgx.ErrNoRows, http.StatusNotFound, CodeNotFound},
		{"ErrNoDraftExists", domain.ErrNoDraftExists, http.StatusNotFound, CodeDraftNotFound},
		{"wrapped sentinel", fmt.Errorf("service layer: %w", domain.ErrNotFound), http.StatusNotFound, CodeNotFound},
		// 401 / 403
		{"ErrUnauthorized", domain.ErrUnauthorized, http.StatusUnauthorized, CodeUnauthorized},
		{"ErrForbidden", domain.ErrForbidden, http.StatusForbidden, CodeForbidden},
		{"ErrPlanQuotaExceeded", domain.ErrPlanQuotaExceeded, http.StatusForbidden, CodePlanQuota},
		// 409
		{"ErrNoActiveVersion", domain.ErrNoActiveVersion, http.StatusConflict, CodeNoActiveVersion},
		{"ErrDraftAlreadyExists", domain.ErrDraftAlreadyExists, http.StatusConflict, CodeDraftAlreadyExists},
		{"ErrDuplicateTemplateKey", domain.ErrDuplicateTemplateKey, http.StatusConflict, CodeDuplicateKey},
		{"ErrDraftConcurrency", domain.ErrDraftConcurrency, http.StatusConflict, CodeDraftConcurrency},
		{"ErrInvalidVersionStatus", domain.ErrInvalidVersionStatus, http.StatusConflict, CodeInvalidStatus},
		{"ErrVersionNotDraft", domain.ErrVersionNotDraft, http.StatusConflict, CodeInvalidStatus},
		{"ErrVersionNotPublished", domain.ErrVersionNotPublished, http.StatusConflict, CodeInvalidStatus},
		{"ErrVersionAlreadyPublished", domain.ErrVersionAlreadyPublished, http.StatusConflict, CodeInvalidStatus},
		{"ErrActiveInstancesExist", domain.ErrActiveInstancesExist, http.StatusConflict, CodeActiveInstances},
		{"ErrStructuralDivergence", domain.ErrStructuralDivergence, http.StatusConflict, CodeStructuralDiv},
		{"ErrIdempotencyKeyReplay", domain.ErrIdempotencyKeyReplay, http.StatusConflict, CodeIdempotencyReplay},
		// 422
		{"ErrAssigneeIneligible", domain.ErrAssigneeIneligible, http.StatusUnprocessableEntity, CodeAssigneeIneligible},
		// 503
		{"ErrUpstreamUnavailable", domain.ErrUpstreamUnavailable, http.StatusServiceUnavailable, CodeUpstream},
		// 500 fallback
		{"unknown error", errors.New("something unexpected"), http.StatusInternalServerError, CodeInternal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestCtx("/test-path")
			errResponse(c, tt.err)

			if w.Code != tt.wantStatus {
				t.Errorf("HTTP status = %d, want %d", w.Code, tt.wantStatus)
			}

			p := decodeProblem(t, w.Body.Bytes())
			if p.ErrorCode != string(tt.wantCode) {
				t.Errorf("errorCode = %q, want %q", p.ErrorCode, tt.wantCode)
			}
			if p.Status != tt.wantStatus {
				t.Errorf("body.status = %d, want %d", p.Status, tt.wantStatus)
			}
			if p.Instance != "/test-path" {
				t.Errorf("instance = %q, want %q", p.Instance, "/test-path")
			}
			if p.Type == "" {
				t.Error("type must not be empty")
			}
			if p.Title == "" {
				t.Error("title must not be empty")
			}
		})
	}
}

func TestErrResponse_ValidationFailedError(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		wantParamCount  int
		wantFirstNodeID string
		wantFirstCode   ErrCode
	}{
		{
			name: "direct",
			err: &domain.ValidationFailedError{
				Errors: []domain.BPMNValidationError{
					{Code: domain.BPMNErrCycleDetected, NodeID: "Node_1", Message: "cycle detected"},
					{Code: domain.BPMNErrDanglingNode, NodeID: "Node_2", Message: "dangling node"},
				},
			},
			wantParamCount:  2,
			wantFirstNodeID: "Node_1",
			wantFirstCode:   ErrCode(domain.BPMNErrCycleDetected),
		},
		{
			name: "wrapped",
			err: fmt.Errorf("publish: %w", &domain.ValidationFailedError{
				Errors: []domain.BPMNValidationError{
					{Code: domain.BPMNErrNoStartEvent, Message: "no start event"},
				},
			}),
			wantParamCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestCtx("/validate")
			errResponse(c, tt.err)

			if w.Code != http.StatusUnprocessableEntity {
				t.Errorf("status = %d, want 422", w.Code)
			}
			p := decodeProblem(t, w.Body.Bytes())
			if p.ErrorCode != string(CodeBPMNValidation) {
				t.Errorf("errorCode = %q, want %q", p.ErrorCode, CodeBPMNValidation)
			}
			if len(p.ValidationErrors) != tt.wantParamCount {
				t.Fatalf("validationErrors len = %d, want %d", len(p.ValidationErrors), tt.wantParamCount)
			}
			if tt.wantFirstNodeID != "" && p.ValidationErrors[0].Field != tt.wantFirstNodeID {
				t.Errorf("validationErrors[0].field = %q, want %q", p.ValidationErrors[0].Field, tt.wantFirstNodeID)
			}
			elements := decodeBPMNErrors(t, p)
			if len(elements) != tt.wantParamCount {
				t.Fatalf("bpmnErrors len = %d, want %d", len(elements), tt.wantParamCount)
			}
			if tt.wantFirstNodeID != "" && elements[0].Element != tt.wantFirstNodeID {
				t.Errorf("bpmnErrors[0].element = %q, want %q", elements[0].Element, tt.wantFirstNodeID)
			}
			if tt.wantFirstCode != "" && elements[0].Code != string(tt.wantFirstCode) {
				t.Errorf("bpmnErrors[0].code = %q, want %q", elements[0].Code, tt.wantFirstCode)
			}
		})
	}
}

func TestWriteProblem(t *testing.T) {
	tests := []struct {
		name            string
		status          int
		code            ErrCode
		detail          string
		wantContentType string
		wantType        string
	}{
		{
			name:            "sets the problem content type",
			status:          http.StatusNotFound,
			code:            CodeNotFound,
			detail:          "test detail",
			wantContentType: "application/problem+json",
		},
		{
			name:     "a platform code at another status is a definition type",
			status:   http.StatusTeapot,
			code:     CodeInternal,
			detail:   "teapot",
			wantType: "https://errors.company.com/definition/internal-error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestCtx("/test")
			writeProblem(c, tt.status, tt.code, tt.detail, nil)
			if tt.wantContentType != "" {
				if ct := w.Header().Get("Content-Type"); ct != tt.wantContentType {
					t.Errorf("Content-Type = %q, want %q", ct, tt.wantContentType)
				}
			}
			if tt.wantType != "" {
				p := decodeProblem(t, w.Body.Bytes())
				if p.Type != tt.wantType {
					t.Errorf("type = %q, want %q", p.Type, tt.wantType)
				}
			}
		})
	}
}

func TestErrResponse_RecordsTheCauseOnTheContextAndWritesTheMappedStatus(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{"5xx", errors.New("unexpected failure"), http.StatusInternalServerError},
		{"4xx", domain.ErrNotFound, http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestCtx("/api/v1/something")
			errResponse(c, tt.err)
			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if last := c.Errors.Last(); last == nil || !errors.Is(last.Err, tt.err) {
				t.Errorf("c.Errors.Last() = %v, want %v", last, tt.err)
			}
		})
	}
}

func TestErrResponse_WithRequestContext_The5xxCarriesTheTenantAndNoDetail(t *testing.T) {
	r := gin.New()
	for _, mw := range gincommon.ProtectedMiddlewares(gincommon.Config{}) {
		r.Use(mw)
	}
	r.GET("/test", func(c *gin.Context) {
		errResponse(c, errors.New("something internal"))
	})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("x-tenant-id", "11111111-1111-1111-1111-111111111111")
	req.Header.Set("x-user-id", "22222222-2222-2222-2222-222222222222")
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	p := decodeProblem(t, w.Body.Bytes())
	if p.TenantID != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("tenantId = %q", p.TenantID)
	}
	if p.Detail != "" {
		t.Errorf("detail = %q, want none on a 5xx", p.Detail)
	}
	if bytes.Contains(w.Body.Bytes(), []byte("something internal")) {
		t.Errorf("the cause leaked into the body: %s", w.Body.String())
	}
}

func TestMappedProblem_AnErrorNoCaseKnows_IsLeftUnclassifiedSoThePlatformCountsAndLogsIt(t *testing.T) {
	p := mappedProblem(errors.New("pq: connection reset"))

	if !p.Unclassified() {
		t.Fatal("an unexpected error must reach the library unclassified, so the platform counts it and logs its error chain")
	}
	if p.Status() != http.StatusInternalServerError || p.Err == nil {
		t.Fatalf("want a 500 carrying its cause, got status %d, cause %v", p.Status(), p.Err)
	}
}

func TestMappedProblem_AnErrorACaseKnows_IsClassified(t *testing.T) {
	for name, err := range map[string]error{
		"not found":            domain.ErrNotFound,
		"upstream unavailable": domain.ErrUpstreamUnavailable,
		"a client hang-up":     context.Canceled,
	} {
		if mappedProblem(err).Unclassified() {
			t.Errorf("%s is a known failure and must not count as unclassified", name)
		}
	}
}

func TestLogForbiddenXML(t *testing.T) {
	tests := []struct {
		name      string
		nilLogger bool
		err       error
		useRC     bool
		wantWarns int
	}{
		{name: "warns on forbidden XML", err: domain.ErrForbiddenXML, wantWarns: 1},
		{name: "skips nil logger", nilLogger: true, err: domain.ErrForbiddenXML},
		{name: "skips non-forbidden error", err: errors.New("some other parse error")},
		{name: "warns with request context", err: domain.ErrForbiddenXML, useRC: true, wantWarns: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := &spyLogger{}
			var svc Services
			if !tt.nilLogger {
				svc.Log = log
			}
			h := New(svc)

			if tt.useRC {
				r := gin.New()
				for _, mw := range gincommon.ProtectedMiddlewares(gincommon.Config{}) {
					r.Use(mw)
				}
				r.GET("/upload", func(c *gin.Context) { h.logForbiddenXML(c, tt.err) })
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/upload", nil)
				req.Header.Set("x-tenant-id", "11111111-1111-1111-1111-111111111111")
				req.Header.Set("x-user-id", "22222222-2222-2222-2222-222222222222")
				r.ServeHTTP(w, req)
			} else {
				c, _ := newTestCtx("/api/v1/upload")
				h.logForbiddenXML(c, tt.err)
			}

			if log.warns != tt.wantWarns {
				t.Errorf("warns = %d, want %d", log.warns, tt.wantWarns)
			}
		})
	}
}

func TestErrResponse_AClientHangUpOrUnavailableUpstream_Answers503(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"bare cancel", context.Canceled},
		{"wrapped cancel", fmt.Errorf("get workflow: %w", context.Canceled)},
		{"cancel mapped as unavailable by the store", fmt.Errorf("%w: %w", domain.ErrUpstreamUnavailable, context.Canceled)},
		{"deadline passed", fmt.Errorf("get workflow: %w", context.DeadlineExceeded)},
		{"unavailable without a cancel", fmt.Errorf("calling execution: %w", domain.ErrUpstreamUnavailable)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestCtx("/api/v1/workflows")

			errResponse(c, tc.err)

			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("status = %d, want 503", w.Code)
			}
			if p := decodeProblem(t, w.Body.Bytes()); p.ErrorCode != string(CodeUpstream) {
				t.Errorf("errorCode = %q, want %q", p.ErrorCode, CodeUpstream)
			}
		})
	}
}
