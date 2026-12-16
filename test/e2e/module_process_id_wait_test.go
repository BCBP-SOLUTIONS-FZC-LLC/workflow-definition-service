//go:build integration

package e2e_test

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	pgadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/bpmn_compiler"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/test/fixtures"
)

type modulesHeldAfterFirstInsert struct {
	port.ModuleRepository
	once     sync.Once
	inserted chan struct{}
	release  chan struct{}
}

func (m *modulesHeldAfterFirstInsert) Create(ctx context.Context, module *domain.Module) error {
	if err := m.ModuleRepository.Create(ctx, module); err != nil {
		return err
	}
	m.once.Do(func() {
		close(m.inserted)
		<-m.release
	})
	return nil
}

func advisoryLockWaiterExists(ctx context.Context, t *testing.T, pool *pgcommon.Pool) bool {
	t.Helper()
	var waiting bool
	err := pool.WithConn(ctx, func(ctx context.Context, conn *pgxpool.Conn) error {
		return conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waiting)
	})
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	return waiting
}

func TestE2E_ATenantCreateWaitsForAnUnfinishedGlobalCreateOfItsProcessIDAndIsRefused(t *testing.T) {
	ctx := context.Background()
	ownerPool, dsn := fixtures.NewTestPoolAndDSN(t)
	tenantID, userID := uuid.New(), uuid.New()
	tenantPool := fixtures.NewRestrictedRolePool(t, dsn, false, &tenantID, &userID)
	systemPool := fixtures.NewRestrictedRolePool(t, dsn, true, nil, nil)
	held := &modulesHeldAfterFirstInsert{
		ModuleRepository: pgadapter.NewModuleRepo(systemPool),
		inserted:         make(chan struct{}),
		release:          make(chan struct{}),
	}
	compiler := bpmn_compiler.New()
	svc := service.NewModuleService(service.ModuleDeps{
		Transactor:       pgadapter.NewTransactor(tenantPool),
		GlobalTransactor: pgadapter.NewTransactor(systemPool),
		Modules:          pgadapter.NewModuleRepo(tenantPool),
		GlobalModules:    held,
		Versions:         pgadapter.NewModuleVersionRepo(tenantPool),
		GlobalVersions:   pgadapter.NewModuleVersionRepo(systemPool),
		WorkflowVersions: pgadapter.NewWorkflowVersionRepo(tenantPool),
		Compiler:         compiler,
	})
	processRef := regexp.MustCompile(`"P1"`)
	tenantXML := processRef.ReplaceAllString(minimalBPMN, `"Held"`)
	globalXML := processRef.ReplaceAllString(globalModuleBPMN, `"Held"`)

	globalDone := make(chan error, 1)
	go func() {
		_, _, err := svc.Create(ctx, tenantID, userID, service.CreateModuleReq{Name: "global", BPMNXML: globalXML, Scope: domain.ScopeGlobal})
		globalDone <- err
	}()
	select {
	case <-held.inserted:
	case err := <-globalDone:
		t.Fatalf("the global create finished before its insert was held: %v", err)
	}

	tenantDone := make(chan error, 1)
	go func() {
		_, _, err := svc.Create(ctx, tenantID, userID, service.CreateModuleReq{Name: "tenant", BPMNXML: tenantXML})
		tenantDone <- err
	}()

	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !advisoryLockWaiterExists(ctx, t, ownerPool) {
		select {
		case err := <-tenantDone:
			close(held.release)
			globalErr := <-globalDone
			t.Fatalf("the tenant create finished (%v) while a global create of the same process id was unfinished (it ended with %v); it must wait for it", err, globalErr)
		case <-poll.C:
		}
	}

	close(held.release)
	if err := <-globalDone; err != nil {
		t.Fatalf("global create: %v", err)
	}
	if err := <-tenantDone; !errors.Is(err, domain.ErrModuleProcessIDTaken) {
		t.Fatalf("tenant create: got %v, want %v", err, domain.ErrModuleProcessIDTaken)
	}
}
