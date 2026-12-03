package observability

import (
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgmetrics"
)

type Logger interface {
	Debug(msg string, fields map[string]any)
	Info(msg string, fields map[string]any)
	Warn(msg string, fields map[string]any)
	Error(msg string, fields map[string]any)
}

type metricWarning struct {
	metric string
	err    error
}

type registration struct {
	warnings []metricWarning
	err      error
}

type libraryMetrics struct {
	name string
	init func() registration
}

func InitTelemetry(ginCfg gincommon.Config, log Logger) (func(), error) {
	shutdown, err := gincommon.InitTracingWithConfig(gincommon.TracingConfig{
		ServiceName:  ginCfg.ServiceName,
		BuildVersion: ginCfg.BuildVersion,
		Domain:       ginCfg.Domain,
		Environment:  ginCfg.Environment,
		Logger:       ginCfg.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("tracing: %w", err)
	}

	_ = gincommon.ObservabilityMiddlewares(ginCfg)
	Register()

	identity := gincommon.MetricsConstLabels()
	registerer := gincommon.MetricsRegisterer()

	libraries := []libraryMetrics{
		{"platform-events", func() registration {
			warnings, err := events.InitMetrics(events.MetricsIdentityFromLabels(identity), registerer)
			out := make([]metricWarning, 0, len(warnings))
			for _, w := range warnings {
				out = append(out, metricWarning{metric: w.Metric, err: w.Err})
			}
			return registration{warnings: out, err: err}
		}},
		{"platform-pgcommon", func() registration {
			warnings, err := pgmetrics.InitWithIdentity(pgmetrics.IdentityFromLabels(identity), registerer)
			out := make([]metricWarning, 0, len(warnings))
			for _, w := range warnings {
				out = append(out, metricWarning{metric: w.Metric, err: w.Err})
			}
			return registration{warnings: out, err: err}
		}},
	}
	for _, lib := range libraries {
		reg := lib.init()
		if reg.err != nil {
			shutdown()
			return nil, fmt.Errorf("%s metrics: %w", lib.name, reg.err)
		}
		for _, w := range reg.warnings {
			log.Warn(lib.name+" metric not registered", map[string]any{"metric": w.metric, "error": w.err.Error()})
		}
	}

	return shutdown, nil
}
