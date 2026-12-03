package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"
)

func TestRouter_UnroutedAndWrongMethod_AreTheLibrarysProblems(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		target     string
		wantStatus int
		wantCode   string
		wantType   string
	}{
		{"unknown path", http.MethodGet, "/api/v1/nowhere", http.StatusNotFound, "ROUTE_NOT_FOUND", "https://errors.company.com/platform/not-found"},
		{"encoded slash", http.MethodGet, "/api/v1/internal%2Fevents", http.StatusNotFound, "ROUTE_NOT_FOUND", "https://errors.company.com/platform/not-found"},
		{"wrong method", http.MethodPut, "/api/v1/workflows", http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "https://errors.company.com/platform/method-not-allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()

			newUnroutedEngine("test").ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, strings.NewReader("{}")))

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			require.True(t, problem.IsProblemContentType(w.Header().Get("Content-Type")))
			p, err := problem.Decode(w.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.wantType, p.Type)
			assert.Equal(t, tc.wantCode, p.ErrorCode)
			assert.NotEmpty(t, p.TraceID)
		})
	}
}
