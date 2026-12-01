package designate

import (
	"database/sql"
	"log/slog"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/vexxhost/openstack_database_exporter/internal/testutil"
	designatedb "github.com/vexxhost/openstackdb/designate/db"
)

const expectedZoneMetrics = `
# HELP openstack_designate_recordsets recordsets
# TYPE openstack_designate_recordsets gauge
openstack_designate_recordsets{tenant_id="",zone_id="2150b1bf-dee2-4221-9d85-11f7886fb15f",zone_name="example.net."} 0
openstack_designate_recordsets{tenant_id="4335d1f0-f793-11e2-b778-0800200c9a66",zone_id="a86dba58-0043-4cc6-a1bb-69d5e86f3ca3",zone_name="example.org."} 2
# HELP openstack_designate_up up
# TYPE openstack_designate_up gauge
openstack_designate_up 1
# HELP openstack_designate_zone_status zone_status
# TYPE openstack_designate_zone_status gauge
openstack_designate_zone_status{id="2150b1bf-dee2-4221-9d85-11f7886fb15f",name="example.net.",status="ERROR",tenant_id="",type="SECONDARY"} 3
openstack_designate_zone_status{id="a86dba58-0043-4cc6-a1bb-69d5e86f3ca3",name="example.org.",status="ACTIVE",tenant_id="4335d1f0-f793-11e2-b778-0800200c9a66",type="PRIMARY"} 1
# HELP openstack_designate_zones zones
# TYPE openstack_designate_zones gauge
openstack_designate_zones 2
`

const expectedRecordsetStatus = `# HELP openstack_designate_recordsets_status recordsets_status
# TYPE openstack_designate_recordsets_status gauge
openstack_designate_recordsets_status{id="0d6ed29e-f23e-4c30-bd85-531ef3db0574",name="example.org.",status="ACTIVE",type="NS",zone_id="a86dba58-0043-4cc6-a1bb-69d5e86f3ca3",zone_name="example.org."} 1
openstack_designate_recordsets_status{id="f7b10e9b-0cae-4a91-b162-562bc6096648",name="example.org.",status="PENDING",type="A",zone_id="a86dba58-0043-4cc6-a1bb-69d5e86f3ca3",zone_name="example.org."} 0
`

const expectedDown = `
# HELP openstack_designate_up up
# TYPE openstack_designate_up gauge
openstack_designate_up 0
`

var (
	zoneColumns            = []string{"id", "name", "tenant_id", "status", "type"}
	recordsetCountColumns  = []string{"zone_id", "zone_name", "tenant_id", "recordset_count"}
	recordsetStatusColumns = []string{"id", "name", "type", "zone_id", "zone_name", "status"}
)

func expectZoneQueries(mock sqlmock.Sqlmock) {
	const zoneID = "a86dba5800434cc6a1bb69d5e86f3ca3"
	const emptyZoneID = "2150b1bfdee242219d8511f7886fb15f"
	const tenantID = "4335d1f0-f793-11e2-b778-0800200c9a66"
	mock.ExpectQuery(regexp.QuoteMeta(designatedb.ZoneGetAll)).WillReturnRows(sqlmock.NewRows(zoneColumns).
		AddRow(zoneID, "example.org.", tenantID, "ACTIVE", "PRIMARY").
		AddRow(emptyZoneID, "example.net.", nil, "ERROR", "SECONDARY"))
	mock.ExpectQuery(regexp.QuoteMeta(designatedb.RecordsetCountByZone)).WillReturnRows(sqlmock.NewRows(recordsetCountColumns).
		AddRow(zoneID, "example.org.", tenantID, 2).
		AddRow(emptyZoneID, "example.net.", nil, 0))
}

func TestZonesCollector(t *testing.T) {
	statusQuery := regexp.QuoteMeta(designatedb.RecordsetGetAllWithStatus)
	testutil.RunCollectorTests(t, []testutil.CollectorTestCase{
		{
			Name: "zones and recordsets",
			SetupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				expectZoneQueries(mock)
				mock.ExpectQuery(statusQuery).WillReturnRows(sqlmock.NewRows(recordsetStatusColumns).
					AddRow("f7b10e9b0cae4a91b162562bc6096648", "example.org.", "A", "a86dba5800434cc6a1bb69d5e86f3ca3", "example.org.", "PENDING").
					AddRow("0d6ed29ef23e4c30bd85531ef3db0574", "example.org.", "NS", "a86dba5800434cc6a1bb69d5e86f3ca3", "example.org.", "ACTIVE"))
				mock.ExpectCommit()
			},
			ExpectedMetrics: expectedZoneMetrics + expectedRecordsetStatus,
		},
		{
			Name: "empty database",
			SetupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				mock.ExpectQuery(regexp.QuoteMeta(designatedb.ZoneGetAll)).WillReturnRows(sqlmock.NewRows(zoneColumns))
				mock.ExpectQuery(regexp.QuoteMeta(designatedb.RecordsetCountByZone)).WillReturnRows(sqlmock.NewRows(recordsetCountColumns))
				mock.ExpectQuery(statusQuery).WillReturnRows(sqlmock.NewRows(recordsetStatusColumns))
				mock.ExpectCommit()
			},
			ExpectedMetrics: `
# HELP openstack_designate_up up
# TYPE openstack_designate_up gauge
openstack_designate_up 1
# HELP openstack_designate_zones zones
# TYPE openstack_designate_zones gauge
openstack_designate_zones 0
`,
		},
		{
			Name: "database unreachable",
			SetupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin().WillReturnError(sql.ErrConnDone)
			},
			ExpectedMetrics: expectedDown,
		},
		{
			Name: "recordset status query failure",
			SetupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				expectZoneQueries(mock)
				mock.ExpectQuery(statusQuery).WillReturnError(sql.ErrConnDone)
				mock.ExpectRollback()
			},
			ExpectedMetrics: expectedDown,
		},
	}, func(db *sql.DB, logger *slog.Logger) *ZonesCollector {
		return NewZonesCollector(db, false, logger)
	})
}

func TestZonesCollectorRecordsetStatusDisabled(t *testing.T) {
	testutil.RunCollectorTests(t, []testutil.CollectorTestCase{
		{
			Name: "skips recordset status query",
			SetupMock: func(mock sqlmock.Sqlmock) {
				mock.ExpectBegin()
				expectZoneQueries(mock)
				mock.ExpectCommit()
			},
			ExpectedMetrics: expectedZoneMetrics,
		},
	}, func(db *sql.DB, logger *slog.Logger) *ZonesCollector {
		return NewZonesCollector(db, true, logger)
	})
}
