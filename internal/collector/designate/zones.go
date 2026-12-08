package designate

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vexxhost/openstack_database_exporter/internal/util"
	designatedb "github.com/vexxhost/openstackdb/designate/db"
)

var (
	upDesc         = prometheus.NewDesc(prometheus.BuildFQName(Namespace, Subsystem, "up"), "up", nil, nil)
	zonesDesc      = prometheus.NewDesc(prometheus.BuildFQName(Namespace, Subsystem, "zones"), "zones", nil, nil)
	zoneStatusDesc = prometheus.NewDesc(
		prometheus.BuildFQName(Namespace, Subsystem, "zone_status"), "zone_status",
		[]string{"id", "name", "status", "tenant_id", "type"}, nil,
	)
	recordsetsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(Namespace, Subsystem, "recordsets"), "recordsets",
		[]string{"zone_id", "zone_name", "tenant_id"}, nil,
	)
	recordsetsStatusDesc = prometheus.NewDesc(
		prometheus.BuildFQName(Namespace, Subsystem, "recordsets_status"), "recordsets_status",
		[]string{"id", "name", "status", "zone_id", "zone_name", "type"}, nil,
	)
	statuses = []string{"PENDING", "ACTIVE", "DELETED", "ERROR"}
)

type ZonesCollector struct {
	db                      *sql.DB
	disableRecordsetsStatus bool
	logger                  *slog.Logger
}

func NewZonesCollector(db *sql.DB, disableRecordsetsStatus bool, logger *slog.Logger) *ZonesCollector {
	return &ZonesCollector{
		db:                      db,
		disableRecordsetsStatus: disableRecordsetsStatus,
		logger:                  logger.With("namespace", Namespace, "subsystem", Subsystem, "collector", "zones"),
	}
}

func (c *ZonesCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- upDesc
	ch <- zonesDesc
	ch <- zoneStatusDesc
	ch <- recordsetsDesc
	if !c.disableRecordsetsStatus {
		ch <- recordsetsStatusDesc
	}
}

func (c *ZonesCollector) Collect(ch chan<- prometheus.Metric) {
	if err := c.collectMetrics(context.Background(), ch); err != nil {
		c.logger.Error("failed to query Designate zones and recordsets", "error", err)
		ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 1)
}

func (c *ZonesCollector) collectMetrics(ctx context.Context, ch chan<- prometheus.Metric) error {
	// Each metric family reads from the same snapshot while zones or records change.
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin scrape transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := designatedb.New(tx)

	zones, err := queries.ZoneGetAll(ctx)
	if err != nil {
		return fmt.Errorf("query zones: %w", err)
	}
	counts, err := queries.RecordsetCountByZone(ctx)
	if err != nil {
		return fmt.Errorf("query recordset counts: %w", err)
	}
	var recordsets []designatedb.RecordsetGetAllWithStatusRow
	if !c.disableRecordsetsStatus {
		recordsets, err = queries.RecordsetGetAllWithStatus(ctx)
		if err != nil {
			return fmt.Errorf("query recordset status: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit scrape transaction: %w", err)
	}

	for _, zone := range zones {
		ch <- prometheus.MustNewConstMetric(zoneStatusDesc, prometheus.GaugeValue,
			designateStatusValue(zone.Status), zone.ID, zone.Name, zone.Status, zone.TenantID.String, zone.Type)
	}
	for _, count := range counts {
		ch <- prometheus.MustNewConstMetric(recordsetsDesc, prometheus.GaugeValue,
			float64(count.RecordsetCount), count.ZoneID, count.ZoneName, count.TenantID.String)
	}
	for _, recordset := range recordsets {
		ch <- prometheus.MustNewConstMetric(recordsetsStatusDesc, prometheus.GaugeValue,
			designateStatusValue(recordset.Status), recordset.ID, recordset.Name, recordset.Status,
			recordset.ZoneID, recordset.ZoneName, recordset.Type)
	}
	ch <- prometheus.MustNewConstMetric(zonesDesc, prometheus.GaugeValue, float64(len(zones)))
	return nil
}

func designateStatusValue(status string) float64 {
	return util.StatusToValue(strings.ToUpper(status), statuses)
}
