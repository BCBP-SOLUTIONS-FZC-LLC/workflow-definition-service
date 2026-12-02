package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
)

func sharedProblem(t *testing.T, w *httptest.ResponseRecorder, status int) (*problem.Problem, map[string]any) {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())
	require.True(t, problem.IsProblemContentType(w.Header().Get("Content-Type")), w.Header().Get("Content-Type"))
	raw := map[string]any{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	p, err := problem.Decode(strings.NewReader(w.Body.String()))
	require.NoError(t, err)
	assert.Equal(t, status, p.Status)
	assert.NotEmpty(t, p.Title)
	assert.NotContains(t, raw, "code")
	assert.NotContains(t, raw, "invalid_params")
	assert.NotContains(t, raw, "trace_id")
	return p, raw
}

func draftGetting(err error) *fakeDraftSvc {
	return &fakeDraftSvc{get: func(context.Context, uuid.UUID, uuid.UUID) (*domain.WorkflowVersion, error) {
		return nil, err
	}}
}

func TestErrors_ADomainRefusal_IsTheSharedProblemOfTheDefinitionDomain(t *testing.T) {
	h := newHandler(&fakeWorkflowSvc{}, draftGetting(domain.ErrNoDraftExists), &fakeVersionSvc{}, &fakeValidationSvc{})

	w := do(newRouter(h), adminReq(http.MethodGet, "/api/v1/workflows/"+testWFID.String()+"/draft", nil))

	p, _ := sharedProblem(t, w, http.StatusNotFound)
	assert.Equal(t, "DRAFT_NOT_FOUND", p.ErrorCode)
	assert.Equal(t, "https://errors.company.com/definition/draft-not-found", p.Type)
	assert.Equal(t, testTenantID.String(), p.TenantID)
	assert.NotEmpty(t, p.TraceID)
}

func TestErrors_ADraftConflict_CarriesTheCurrentRecordVersion(t *testing.T) {
	h := newHandler(&fakeWorkflowSvc{}, draftGetting(&domain.DraftConcurrencyError{Current: 7}), &fakeVersionSvc{}, &fakeValidationSvc{})

	w := do(newRouter(h), adminReq(http.MethodGet, "/api/v1/workflows/"+testWFID.String()+"/draft", nil))

	p, raw := sharedProblem(t, w, http.StatusConflict)
	assert.Equal(t, "DRAFT_CONCURRENCY", p.ErrorCode)
	assert.EqualValues(t, 7, raw["current_record_version"])
}

func TestErrors_AnUnexpectedError_IsA500WithoutItsText(t *testing.T) {
	h := newHandler(&fakeWorkflowSvc{}, draftGetting(errors.New("pq: relation secret_table does not exist")), &fakeVersionSvc{}, &fakeValidationSvc{})

	w := do(newRouter(h), adminReq(http.MethodGet, "/api/v1/workflows/"+testWFID.String()+"/draft", nil))

	p, _ := sharedProblem(t, w, http.StatusInternalServerError)
	assert.Equal(t, "INTERNAL_ERROR", p.ErrorCode)
	assert.NotContains(t, w.Body.String(), "secret_table")
}

func TestErrors_BPMNValidation_CarriesEachElementsCodeInBpmnErrors(t *testing.T) {
	wf := &fakeWorkflowSvc{create: func(context.Context, uuid.UUID, uuid.UUID, string, string, string, string) (*domain.Workflow, *domain.WorkflowVersion, error) {
		return nil, nil, &domain.ValidationFailedError{Errors: []domain.BPMNValidationError{
			{Code: domain.BPMNErrCandidateGroupsEmpty, NodeID: "Task_1", Message: "missing role"},
			{Code: domain.BPMNErrUnmatchedGateway, NodeID: "GW_1", Message: "no matching join"},
		}}
	}}
	h := newHandler(wf, &fakeDraftSvc{}, &fakeVersionSvc{}, &fakeValidationSvc{})
	body := map[string]string{"name": "Leave", "key": "leave", "bpmn_xml": "<definitions/>"}

	w := do(newRouter(h), adminReq(http.MethodPost, "/api/v1/workflows", body))

	p, raw := sharedProblem(t, w, http.StatusUnprocessableEntity)
	assert.Equal(t, "BPMN_VALIDATION_FAILED", p.ErrorCode)
	assert.ElementsMatch(t, []problem.FieldError{
		{Field: "Task_1", Message: "missing role"},
		{Field: "GW_1", Message: "no matching join"},
	}, p.ValidationErrors)
	assert.ElementsMatch(t, []any{
		map[string]any{"element": "Task_1", "code": "CANDIDATE_GROUPS_EMPTY", "message": "missing role"},
		map[string]any{"element": "GW_1", "code": "UNMATCHED_GATEWAY", "message": "no matching join"},
	}, raw["bpmnErrors"])
}

func TestErrors_ABodyThatIsNotJSON_IsTheSharedValidationFailedProblem(t *testing.T) {
	h := newHandler(&fakeWorkflowSvc{}, &fakeDraftSvc{}, &fakeVersionSvc{}, &fakeValidationSvc{})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/workflows", strings.NewReader(`{"name":`))
	r.Header = adminReq(http.MethodPost, "/api/v1/workflows", nil).Header.Clone()

	w := do(newRouter(h), r)

	p, _ := sharedProblem(t, w, http.StatusBadRequest)
	assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
	assert.Equal(t, "https://errors.company.com/platform/validation-failed", p.Type)
	assert.Equal(t, "The request body is not valid JSON.", p.Detail)
}
