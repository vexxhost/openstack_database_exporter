package designate

import (
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vexxhost/openstack_database_exporter/internal/util"
	"github.com/vexxhost/openstackdb"
)

const (
	Namespace = "openstack"
	Subsystem = "designate"
)

func RegisterCollectors(registry *prometheus.Registry, databaseURL string, disableRecordsetsStatus bool, logger *slog.Logger) {
	if databaseURL == "" {
		logger.Info("Collector not loaded", "service", "designate", "reason", "database URL not configured")
		return
	}

	conn, err := openstackdb.Connect(databaseURL)
	if err != nil {
		logger.Error("Failed to connect to database", "service", "designate", "error", err)
		registry.MustRegister(util.NewDownCollector(Namespace, Subsystem))
		return
	}

	registry.MustRegister(NewZonesCollector(conn, disableRecordsetsStatus, logger))
	logger.Info("Registered collectors", "service", "designate")
}
