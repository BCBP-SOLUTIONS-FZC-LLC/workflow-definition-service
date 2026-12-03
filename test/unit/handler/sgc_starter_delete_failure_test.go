package handler_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/inbound/http/handler"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
)

type sgCLoggedLine struct {
	msg    string
	fields map[string]any
}

type sgCLog struct {
	mu     sync.Mutex
	errors []sgCLoggedLine
}

func (l *sgCLog) Error(msg string, fields map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, sgCLoggedLine{msg: msg, fields: fields})
}
func (*sgCLog) Debug(string, map[string]any) {}
func (*sgCLog) Info(string, map[string]any)  {}
func (*sgCLog) Warn(string, map[string]any)  {}
func (*sgCLog) Fatal(string, map[string]any) {}

func TestDeleteStarter_UnclassifiedDeleteError_Returns500WithGenericBodyAndLogsTheError(t *testing.T) {
	t.Parallel()

	const driverText = "pq: deadlock detected while deleting row"
	cases := []struct {
		name   string
		delErr error
	}{
		{name: "plain delete error", delErr: errors.New(driverText)},
		{name: "wrapped delete error", delErr: errors.Join(errors.New("delete starter"), errors.New(driverText))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotTenants, gotIDs, deletedTenants, deletedIDs []uuid.UUID
			log := &sgCLog{}
			h := handler.New(handler.Services{
				Starters: &fakeStarterSvc{
					get: func(_ context.Context, tenantID, id uuid.UUID) (*domain.StarterTemplate, error) {
						gotTenants = append(gotTenants, tenantID)
						gotIDs = append(gotIDs, id)
						return &domain.StarterTemplate{ID: id, Scope: domain.ScopeTenant}, nil
					},
					del: func(_ context.Context, tenantID, id uuid.UUID) error {
						deletedTenants = append(deletedTenants, tenantID)
						deletedIDs = append(deletedIDs, id)
						return tc.delErr
					},
				},
				Log: log,
			})

			w := do(newRouter(h), adminReq(http.MethodDelete, "/api/v1/starters/"+testWFID.String(), nil))

			require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
			prob := decodeProblem(t, w)
			assert.Equal(t, "INTERNAL_ERROR", prob["errorCode"])
			assert.EqualValues(t, http.StatusInternalServerError, prob["status"])
			assert.NotContains(t, prob, "detail", "a 500 carries no detail")
			assert.NotContains(t, prob, "starter_id")
			assert.NotContains(t, prob, "message")
			assert.NotContains(t, w.Body.String(), "deadlock")
			assert.NotContains(t, w.Body.String(), "Starter deleted")

			assert.Equal(t, []uuid.UUID{testTenantID}, gotTenants)
			assert.Equal(t, []uuid.UUID{testWFID}, gotIDs)
			assert.Equal(t, []uuid.UUID{testTenantID}, deletedTenants)
			assert.Equal(t, []uuid.UUID{testWFID}, deletedIDs)

			requireOneAttachedCause(t, w, tc.delErr.Error())
			requireOneAttachedCause(t, w, "deadlock")
		})
	}
}
