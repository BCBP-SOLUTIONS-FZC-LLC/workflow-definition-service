package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"
)

func TestStrictBody_RefusalsAreTheSharedStrictBindingProblem(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantDetail string
		wantFields []problem.FieldError
	}{
		{
			name:       "data after the JSON value",
			body:       `{"name":"Leave","key":"leave","bpmn_xml":"<x/>"} {}`,
			wantDetail: "The request body has data after the JSON value.",
		},
		{
			name:       "a field the endpoint does not define",
			body:       `{"name":"Leave","key":"leave","bpmn_xml":"<x/>","colour":"red"}`,
			wantFields: []problem.FieldError{{Field: "colour", Message: "is not a known field"}},
		},
		{
			name:       "a field named in another letter case",
			body:       `{"Name":"Leave","key":"leave","bpmn_xml":"<x/>"}`,
			wantFields: []problem.FieldError{{Field: "Name", Message: "is not a known field"}},
		},
		{
			name: "a wrong-case name and an unknown one are named together",
			body: `{"Name":"Leave","key":"leave","bpmn_xml":"<x/>","colour":"red"}`,
			wantFields: []problem.FieldError{
				{Field: "Name", Message: "is not a known field"},
				{Field: "colour", Message: "is not a known field"},
			},
		},
		{
			name: "a number too large for a float64 does not hide a wrong-case name or an unknown one",
			body: `{"Name":"Leave","key":"leave","bpmn_xml":"<x/>","colour":1e400}`,
			wantFields: []problem.FieldError{
				{Field: "Name", Message: "is not a known field"},
				{Field: "colour", Message: "is not a known field"},
			},
		},
		{
			name:       "a name repeated within one object",
			body:       `{"name":"Leave","key":"leave","bpmn_xml":"<x/>","name":"Holiday"}`,
			wantFields: []problem.FieldError{{Field: "name", Message: "appears more than once"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandler(&fakeWorkflowSvc{}, &fakeDraftSvc{}, &fakeVersionSvc{}, &fakeValidationSvc{})
			r := httptest.NewRequest(http.MethodPost, "/api/v1/workflows", strings.NewReader(tc.body))
			r.Header = adminReq(http.MethodPost, "/api/v1/workflows", nil).Header.Clone()

			w := do(newRouter(h), r)

			p, _ := sharedProblem(t, w, http.StatusBadRequest)
			assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
			if tc.wantDetail != "" {
				assert.Equal(t, tc.wantDetail, p.Detail)
			}
			assert.ElementsMatch(t, tc.wantFields, p.ValidationErrors)
		})
	}
}
