package observability_test

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/logger"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/observability"
)

type warnRecorder struct {
	metrics []any
}

func (*warnRecorder) Debug(string, map[string]any) {}
func (*warnRecorder) Info(string, map[string]any)  {}
func (*warnRecorder) Error(string, map[string]any) {}
func (w *warnRecorder) Warn(_ string, fields map[string]any) {
	w.metrics = append(w.metrics, fields["metric"])
}

func TestInitTelemetry_WithoutAServiceName_FailsBeforeRegisteringAnything(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "none")

	shutdown, err := observability.InitTelemetry(gincommon.Config{Domain: observability.Domain, Environment: "test"}, &warnRecorder{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracing")
	assert.Nil(t, shutdown)
}

func TestInitTelemetry_ALibraryMetricThatCannotBeRegistered_IsWarnedAboutAndStartupContinues(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "none")
	log, err := logger.NewLogger("test")
	require.NoError(t, err)
	cfg := gincommon.Config{
		Logger:       log,
		ServiceName:  "workflow-definition-service",
		BuildVersion: "test",
		Domain:       observability.Domain,
		Environment:  "test",
	}
	_ = gincommon.ObservabilityMiddlewares(cfg)
	for _, name := range []string{"platform_messages_received_total", "platform_db_queries_total"} {
		occupant := prometheus.NewCounterVec(
			prometheus.CounterOpts{Name: name, Help: "occupied before the platform libraries register it"}, []string{"occupied"})
		require.NoError(t, gincommon.MetricsRegisterer().Register(occupant))
		t.Cleanup(func() { gincommon.MetricsRegisterer().Unregister(occupant) })
	}
	warned := &warnRecorder{}

	shutdown, err := observability.InitTelemetry(cfg, warned)

	require.NoError(t, err)
	t.Cleanup(shutdown)
	assert.Contains(t, warned.metrics, "platform_messages_received_total")
	assert.Contains(t, warned.metrics, "platform_db_queries_total")
}
