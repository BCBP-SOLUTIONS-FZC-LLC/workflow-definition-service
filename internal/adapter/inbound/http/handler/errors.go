package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
)

const problemDomain = "definition"

var platformTypes = map[ErrCode]problem.Type{
	CodeBadRequest:           problem.TypeBadRequest,
	CodeUnauthorized:         problem.TypeUnauthorized,
	CodeForbidden:            problem.TypeForbidden,
	CodeNotFound:             problem.TypeNotFound,
	CodePayloadTooLarge:      problem.TypePayloadTooLarge,
	CodeUnsupportedMediaType: problem.TypeUnsupportedMediaType,
	CodeInternal:             problem.TypeInternalError,
}

type domainTypeKey struct {
	code   ErrCode
	status int
}

var domainTypes sync.Map

func problemType(status int, code ErrCode) problem.Type {
	if t, ok := platformTypes[code]; ok && t.Status == status {
		return t
	}
	key := domainTypeKey{code: code, status: status}
	if t, ok := domainTypes.Load(key); ok {
		return t.(problem.Type)
	}
	title := codeTitles[code]
	if title == "" {
		title = http.StatusText(status)
	}
	slug := strings.ToLower(strings.ReplaceAll(string(code), "_", "-"))
	t, _ := domainTypes.LoadOrStore(key, problem.MustType(problemDomain, slug, title, status, string(code)))
	return t.(problem.Type)
}

type invalidParam struct {
	Name   string
	Reason string
}

type moduleUseParam struct {
	WorkflowID    uuid.UUID            `json:"workflow_id"`
	WorkflowKey   string               `json:"workflow_key"`
	Status        domain.VersionStatus `json:"status"`
	VersionNumber *int32               `json:"version_number,omitempty"`
}

type bpmnError struct {
	Element string `json:"element"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func newProblem(status int, code ErrCode, detail string, params []invalidParam) *problem.Error {
	fields := make([]problem.FieldError, len(params))
	for i, p := range params {
		fields[i] = problem.FieldError{Field: p.Name, Message: p.Reason}
	}
	return problem.NewError(problemType(status, code), detail).WithFields(fields...)
}

func writeProblem(c *gin.Context, status int, code ErrCode, detail string, params []invalidParam) {
	gincommon.AbortWithProblem(c, newProblem(status, code, detail, params))
}

type lengthLimit struct {
	field    string
	value    string
	max      int
	notBlank bool
}

func rejectInvalidText(c *gin.Context, limits ...lengthLimit) bool {
	var invalids []invalidParam
	var tooLong, hasNul, hasBlank bool
	for _, l := range limits {
		switch {
		case l.notBlank && strings.TrimSpace(l.value) == "":
			hasBlank = true
			invalids = append(invalids, invalidParam{Name: l.field, Reason: "must not be blank"})
		case strings.ContainsRune(l.value, 0):
			hasNul = true
			invalids = append(invalids, invalidParam{Name: l.field, Reason: "must not contain NUL characters"})
		case utf8.RuneCountInString(l.value) > l.max:
			tooLong = true
			invalids = append(invalids, invalidParam{Name: l.field, Reason: fmt.Sprintf("must not exceed %d characters", l.max)})
		}
	}
	if len(invalids) == 0 {
		return false
	}
	detail := "request fields exceed maximum length"
	switch {
	case hasBlank && (hasNul || tooLong):
		detail = "request fields are blank, exceed maximum length or contain NUL characters"
	case hasBlank:
		detail = "request fields must not be blank"
	case hasNul && tooLong:
		detail = "request fields exceed maximum length or contain NUL characters"
	case hasNul:
		detail = "request fields must not contain NUL characters"
	}
	writeProblem(c, http.StatusUnprocessableEntity, CodeInvalidInput, detail, invalids)
	return true
}

func writeIfTooLarge(c *gin.Context, err error) bool {
	var maxBytesErr *http.MaxBytesError
	if !errors.As(err, &maxBytesErr) {
		return false
	}
	gincommon.AbortWithProblem(c, gincommon.BindingError(err))
	return true
}

func (h *Handler) bindErrResponse(c *gin.Context, err error) {
	gincommon.AbortWithProblem(c, bindProblem(err))
}

func bindProblem(err error) *problem.Error {
	if unknown, ok := errors.AsType[*unknownFieldsError](err); ok {
		fields := make([]problem.FieldError, len(unknown.names))
		for i, name := range unknown.names {
			fields[i] = problem.FieldError{Field: name, Message: "is not a known field"}
		}
		err = problem.NewValidationError(fields...).WithCause(err)
	} else if errors.Is(err, errTrailingData) {
		trailing := problem.NewValidationError().WithCause(err)
		trailing.Detail = "The request body has data after its JSON value."
		err = trailing
	}
	return gincommon.BindingError(err)
}

func SpecUnavailable(c *gin.Context) {
	writeProblem(c, http.StatusInternalServerError, CodeInternal, "the AsyncAPI document is unavailable", nil)
}

func errResponse(c *gin.Context, err error) {
	_ = c.Error(err)
	gincommon.AbortWithProblem(c, mappedProblem(err))
}

func mappedProblem(err error) *problem.Error {
	status, code, detail, params := mapErr(err)
	if status == http.StatusInternalServerError && code == CodeInternal {
		return problem.FromError(err)
	}
	p := newProblem(status, code, detail, params)
	if conflict, ok := errors.AsType[*domain.DraftConcurrencyError](err); ok {
		return p.WithExtension("current_record_version", conflict.Current)
	}
	if inUse, ok := errors.AsType[*domain.ModuleInUseError](err); ok {
		uses := make([]moduleUseParam, len(inUse.Uses))
		for i, u := range inUse.Uses {
			uses[i] = moduleUseParam{WorkflowID: u.WorkflowID, WorkflowKey: u.WorkflowKey, Status: u.Status, VersionNumber: u.VersionNumber}
		}
		return p.WithExtension("uses", uses)
	}
	if quota, ok := errors.AsType[*domain.PlanQuotaError](err); ok {
		return p.WithExtensions(map[string]any{"plan_code": quota.Plan, "limit": quota.Limit, "current_count": quota.Count})
	}
	if valErr, ok := errors.AsType[*domain.ValidationFailedError](err); ok {
		elements := make([]bpmnError, len(valErr.Errors))
		for i, e := range valErr.Errors {
			elements[i] = bpmnError{Element: e.NodeID, Code: string(e.Code), Message: e.Message}
		}
		return p.WithExtension("bpmnErrors", elements)
	}
	return p
}

func mapErr(err error) (status int, code ErrCode, detail string, params []invalidParam) {
	var valErr *domain.ValidationFailedError
	switch {
	case errors.Is(err, domain.ErrUpstreamUnavailable):
		return http.StatusServiceUnavailable, CodeUpstream, "an upstream dependency is temporarily unavailable", nil
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, pgcommon.ErrNoRows):
		return http.StatusNotFound, CodeNotFound, "resource not found", nil
	case errors.Is(err, domain.ErrNoDraftExists):
		return http.StatusNotFound, CodeDraftNotFound, domain.ErrNoDraftExists.Error(), nil
	case errors.Is(err, domain.ErrNoActiveVersion):
		return http.StatusConflict, CodeNoActiveVersion, domain.ErrNoActiveVersion.Error(), nil
	case errors.Is(err, domain.ErrUnauthorized):
		return http.StatusUnauthorized, CodeUnauthorized, err.Error(), nil
	case errors.Is(err, domain.ErrForbidden):
		return http.StatusForbidden, CodeForbidden, err.Error(), nil
	case errors.Is(err, domain.ErrDraftAlreadyExists):
		return http.StatusConflict, CodeDraftAlreadyExists, domain.ErrDraftAlreadyExists.Error(), nil
	case errors.Is(err, domain.ErrDuplicateTemplateKey):
		return http.StatusConflict, CodeDuplicateKey, "a workflow with this key already exists", nil
	case errors.Is(err, domain.ErrRecordVersionRequired):
		return http.StatusBadRequest, CodeBadRequest, "request is missing its optimistic-lock token", []invalidParam{{Name: "record_version", Reason: "is required"}}
	case errors.Is(err, domain.ErrDraftConcurrency):
		return http.StatusConflict, CodeDraftConcurrency, domain.ErrDraftConcurrency.Error(), nil
	case errors.Is(err, domain.ErrInvalidVersionStatus),
		errors.Is(err, domain.ErrVersionNotDraft),
		errors.Is(err, domain.ErrVersionNotPublished),
		errors.Is(err, domain.ErrVersionAlreadyPublished):
		return http.StatusConflict, CodeInvalidStatus, matchedSentinel(err, domain.ErrVersionNotDraft, domain.ErrVersionNotPublished, domain.ErrVersionAlreadyPublished, domain.ErrInvalidVersionStatus), nil
	case errors.Is(err, domain.ErrActiveInstancesExist):
		return http.StatusConflict, CodeActiveInstances, domain.ErrActiveInstancesExist.Error(), nil
	case errors.Is(err, domain.ErrStructuralDivergence):
		return http.StatusConflict, CodeStructuralDiv, domain.ErrStructuralDivergence.Error(), nil
	case errors.Is(err, domain.ErrModuleProcessIDTaken), errors.Is(err, domain.ErrModuleProcessIDChanged):
		return http.StatusConflict, CodeModuleProcessID, matchedSentinel(err, domain.ErrModuleProcessIDTaken, domain.ErrModuleProcessIDChanged), nil
	case errors.Is(err, domain.ErrModuleInUse):
		return http.StatusConflict, CodeModuleInUse,
			"the module is used by published workflow versions or workflow drafts; remove those uses before archiving it", nil
	case errors.Is(err, domain.ErrIdempotencyKeyReplay):
		return http.StatusConflict, CodeIdempotencyReplay, domain.ErrIdempotencyKeyReplay.Error(), nil
	case errors.Is(err, domain.ErrIdempotencyInProgress):
		return http.StatusConflict, CodeIdempotencyRunning, domain.ErrIdempotencyInProgress.Error(), nil
	case errors.Is(err, domain.ErrPlanQuotaExceeded):
		return http.StatusForbidden, CodePlanQuota,
			"the workflow template limit of the plan has been reached; archive a workflow that is no longer used or move to a larger plan", nil
	case errors.Is(err, domain.ErrAssigneeIneligible):
		return http.StatusUnprocessableEntity, CodeAssigneeIneligible, err.Error(), nil
	case errors.Is(err, domain.ErrInvalidConnectorCredentialInput):
		return http.StatusBadRequest, CodeInvalidInput, err.Error(), nil
	case errors.Is(err, domain.ErrInvalidConnectorAliasInput):
		return http.StatusBadRequest, CodeInvalidInput, err.Error(), nil
	case errors.As(err, &valErr):
		p := make([]invalidParam, len(valErr.Errors))
		for i, e := range valErr.Errors {
			p[i] = invalidParam{Name: e.NodeID, Reason: e.Message}
		}
		return http.StatusUnprocessableEntity, CodeBPMNValidation,
			"BPMN semantic or structural validation failed.", p
	case errors.Is(err, domain.ErrMalformedBPMN):
		return http.StatusBadRequest, CodeInvalidBPMNXML, "the BPMN document could not be parsed", nil
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, CodeUpstream, "the request was cancelled or its deadline passed", nil
	default:
		return http.StatusInternalServerError, CodeInternal, "an unexpected error occurred", nil
	}
}

func matchedSentinel(err error, sentinels ...error) string {
	for _, s := range sentinels {
		if errors.Is(err, s) {
			return s.Error()
		}
	}
	return sentinels[0].Error()
}

var errTrailingData = errors.New("request body has data after its JSON value")

const maxEchoedFieldName = 64

func bindStrictJSON(c *gin.Context, obj any) error {
	if c.Request == nil || c.Request.Body == nil {
		return errors.New("invalid request")
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return fmt.Errorf("read request body: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return fmt.Errorf("decode request body: %w", io.EOF)
	}
	if err := checkKnownFields(body, obj); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(obj); err != nil {
		return fmt.Errorf("decode request body: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errTrailingData
	}
	if err := binding.Validator.ValidateStruct(obj); err != nil {
		return fmt.Errorf("validate request body: %w", err)
	}
	return nil
}

func recordVersionFromIfMatch(header string) (int64, bool) {
	value := strings.TrimSpace(header)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
