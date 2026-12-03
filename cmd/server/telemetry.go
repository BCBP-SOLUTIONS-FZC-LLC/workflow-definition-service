package main

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/observability"
)

func ginConfig(cfg *config.Config, log port.Logger) gincommon.Config {
	return gincommon.Config{
		Logger:       log,
		ServiceName:  cfg.OTELServiceName,
		BuildVersion: version,
		Domain:       observability.Domain,
		Environment:  cfg.AppEnv,
	}
}

func initTelemetry(ginCfg gincommon.Config, log port.Logger) (func(), error) {
	return observability.InitTelemetry(ginCfg, log)
}
