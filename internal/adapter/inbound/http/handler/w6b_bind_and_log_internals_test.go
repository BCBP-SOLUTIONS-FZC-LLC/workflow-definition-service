package handler

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port"
)

type w6bLogRecord struct {
	msg    string
	fields map[string]any
}

type w6bRecordingLogger struct {
	mu      sync.Mutex
	errs    []w6bLogRecord
	warnLen int
}

func (l *w6bRecordingLogger) Debug(string, map[string]any) { /* not asserted */ }
func (l *w6bRecordingLogger) Info(string, map[string]any)  { /* not asserted */ }
func (l *w6bRecordingLogger) Fatal(string, map[string]any) { /* not asserted */ }

func (l *w6bRecordingLogger) Warn(string, map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warnLen++
}

func (l *w6bRecordingLogger) Error(msg string, fields map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, w6bLogRecord{msg: msg, fields: fields})
}

var _ port.Logger = (*w6bRecordingLogger)(nil)

func w6bContext(method, path string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, path, nil)
	return c, w
}

func TestErrResponse_ServerErrorWithoutRequestContext_CarriesTheSpanTraceIDAndNoTenant(t *testing.T) {
	traceID := trace.TraceID{0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19}
	spanCtx := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		TraceFlags: trace.FlagsSampled,
	})
	require.True(t, spanCtx.IsValid())

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"unexpected error", errors.New("pool exhausted"), http.StatusInternalServerError, "INTERNAL_ERROR"},
		{"upstream unavailable", fmt.Errorf("calling execution: %w", domain.ErrUpstreamUnavailable), http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, w := w6bContext(http.MethodGet, "/w6b/some/path")
			c.Request = c.Request.WithContext(trace.ContextWithSpanContext(c.Request.Context(), spanCtx))

			errResponse(c, tc.err)

			require.Equal(t, tc.wantStatus, w.Code)
			p := decodeProblem(t, w.Body.Bytes())
			assert.Equal(t, tc.wantCode, p.ErrorCode)
			assert.Equal(t, traceID.String(), p.TraceID)
			assert.Empty(t, p.TenantID)
			assert.Equal(t, "/w6b/some/path", p.Instance)
			assert.NotContains(t, w.Body.String(), tc.err.Error())
		})
	}
}

func TestErrResponse_ServerErrorWithoutSpan_StillCarriesATraceID(t *testing.T) {
	c, w := w6bContext(http.MethodGet, "/w6b/no-span")

	errResponse(c, errors.New("boom"))

	p := decodeProblem(t, w.Body.Bytes())
	assert.Regexp(t, `^[0-9a-f]{32}$`, p.TraceID)
}

func TestRejectInvalidText_CountsRunesNotBytes(t *testing.T) {
	cases := []struct {
		name     string
		value    string
		max      int
		wantFail bool
	}{
		{"five two-byte runes at a limit of five", strings.Repeat("é", 5), 5, false},
		{"six two-byte runes at a limit of five", strings.Repeat("é", 6), 5, true},
		{"three four-byte runes at a limit of three", strings.Repeat("😀", 3), 3, false},
		{"four four-byte runes at a limit of three", strings.Repeat("😀", 4), 3, true},
		{"a combining sequence counts each rune", "éé", 3, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, w := w6bContext(http.MethodPost, "/w6b/text")

			rejected := rejectInvalidText(c, lengthLimit{field: "title", value: tc.value, max: tc.max})

			assert.Equal(t, tc.wantFail, rejected)
			if !tc.wantFail {
				assert.Equal(t, http.StatusOK, w.Code, "nothing is written when the text fits")
				assert.Empty(t, w.Body.String(), "no body is written when the text fits")
				return
			}
			require.Equal(t, http.StatusUnprocessableEntity, w.Code)
			p := decodeProblem(t, w.Body.Bytes())
			assert.Equal(t, string(CodeInvalidInput), p.ErrorCode)
			assert.Equal(t, "https://errors.company.com/definition/invalid-input", p.Type)
			assert.Equal(t, "request fields exceed maximum length", p.Detail)
			assert.Equal(t, []problem.FieldError{{Field: "title", Message: fmt.Sprintf("must not exceed %d characters", tc.max)}}, p.ValidationErrors)
		})
	}
}

type w6bValidated struct {
	Name   string `validate:"required"`
	Kind   string `validate:"oneof=alpha beta"`
	Ceil   int    `validate:"max=3"`
	Always string `validate:"eq=fixed"`
}

func TestBindProblem_ValidatorFailure_IsValidationFailedWithTheLibrarysFieldMessages(t *testing.T) {
	err := validator.New().Struct(w6bValidated{Name: "", Kind: "gamma", Ceil: 9, Always: "other"})
	require.Error(t, err)

	p := bindProblem(fmt.Errorf("validate request body: %w", err))

	assert.Equal(t, http.StatusBadRequest, p.Type.Status)
	assert.Equal(t, "VALIDATION_FAILED", p.Type.Code)
	assert.Equal(t, []problem.FieldError{
		{Field: "Name", Message: "is required"},
		{Field: "Kind", Message: "must be one of: alpha, beta"},
		{Field: "Ceil", Message: "must be at most 3"},
		{Field: "Always", Message: "must equal fixed"},
	}, p.ValidationErrors)
}

func TestBindProblem_ErrorOfNoKnownKind_GivesAFixedDetailAndNoFields(t *testing.T) {
	cases := []struct {
		err        error
		wantDetail string
	}{
		{errors.New("boom"), "The request could not be bound."},
		{fmt.Errorf("decode request body: %w", errors.New("unexpected token")), "The request could not be bound."},
	}
	for _, tc := range cases {
		t.Run(tc.err.Error(), func(t *testing.T) {
			p := bindProblem(tc.err)

			assert.Equal(t, "VALIDATION_FAILED", p.Type.Code)
			assert.Equal(t, tc.wantDetail, p.Detail)
			assert.Empty(t, p.ValidationErrors)
		})
	}
}

func TestBindErrResponse_WritesTheValidationFailedProblem(t *testing.T) {
	c, w := w6bContext(http.MethodPost, "/w6b/bind")

	(&Handler{}).bindErrResponse(c, fmt.Errorf("decode request body: %w", io.EOF))

	require.Equal(t, http.StatusBadRequest, w.Code)
	p := decodeProblem(t, w.Body.Bytes())
	assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
	assert.Equal(t, "The request body is empty.", p.Detail)
}
