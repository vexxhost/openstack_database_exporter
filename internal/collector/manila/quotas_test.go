package manila

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"github.com/vexxhost/openstack_database_exporter/internal/collector/project"
	keystonedb "github.com/vexxhost/openstackdb/keystone/db"
	maniladb "github.com/vexxhost/openstackdb/manila/db"
)

var quotaQueries = []struct {
	query   string
	columns []string
}{
	{maniladb.QuotaClassGetDefault, []string{"resource", "hard_limit"}},
	{maniladb.QuotaGetAllByProject, []string{"project_id", "resource", "hard_limit"}},
	{maniladb.QuotaGetAllByProjectAndUser, []string{"project_id", "user_id", "resource", "hard_limit"}},
	{maniladb.QuotaUsageGetAllByProject, []string{"project_id", "user_id", "resource", "in_use", "reserved"}},
	{maniladb.QuotaGetAllByProjectAndShareType, []string{"project_id", "share_type_id", "share_type_name", "resource", "hard_limit"}},
	{maniladb.QuotaUsageGetAllByProjectAndShareType, []string{"project_id", "share_type_id", "share_type_name", "user_id", "resource", "in_use", "reserved"}},
}

func emptyQuotaRows() []*sqlmock.Rows {
	rows := make([]*sqlmock.Rows, len(quotaQueries))
	for i, q := range quotaQueries {
		rows[i] = sqlmock.NewRows(q.columns)
	}
	return rows
}

func expectQuotaRows(mock sqlmock.Sqlmock, rows []*sqlmock.Rows) {
	for i, q := range quotaQueries {
		mock.ExpectQuery(regexp.QuoteMeta(q.query)).WillReturnRows(rows[i])
	}
}

func TestQuotasCollector(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	metaDB, metaMock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = metaDB.Close() }()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	metaMock.ExpectQuery(regexp.QuoteMeta(keystonedb.ListProjects)).WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "description", "enabled", "domain_id", "parent_id", "is_domain", "tags"}).
			AddRow("p1", "partner", "", 1, "d1", "", 0, "").AddRow("idle", "idle-partner", "", 1, "d2", "", 0, ""))
	resolver := project.NewResolver(logger, keystonedb.New(metaDB), time.Hour)
	rows := emptyQuotaRows()
	rows[0].AddRow("shares", 777).AddRow("snapshot_gigabytes", 555).AddRow("backups", -1).AddRow("encryption_keys", 100)
	rows[1].AddRow("p1", "shares", 0).AddRow("p1", "gigabytes", -1).AddRow("p1", "snapshots", -1).AddRow("p1", "per_share_gigabytes", 64)
	rows[2].AddRow("p1", "u1", "shares", 1).AddRow("user-only", "u2", "shares", 3)
	for i, resource := range manilaQuotaResources {
		if !resource.limitOnly {
			rows[3].AddRow("p1", "u1", resource.name, 2000000000, 1).
				AddRow("p1", "u2", resource.name, 2000000000+i, i+2)
		}
	}
	rows[3].AddRow("usage-only", "u1", "shares", 4, 2).AddRow("p1", nil, "encryption_keys", 100, 0)
	rows[4].AddRow("p1", "t1", "gold", "shares", 5).AddRow("p1", "t1", "gold", "gigabytes", -1).
		AddRow("p1", "t1", "gold", "snapshots", 0).AddRow("type-limit-only", "t1", "gold", "shares", -1)
	for i, resource := range manilaQuotaResources {
		if resource.shareType {
			rows[5].AddRow("p1", "t1", "gold", nil, resource.name, i+10, 2)
		}
	}
	rows[5].AddRow("p1", "t2", "silver", nil, "shares", 6, 1).AddRow("type-usage-only", "t2", "silver", nil, "shares", 3, 1)
	expectQuotaRows(mock, rows)
	defaults := upstreamQuotaDefaults()
	defaults["share_groups"] = 23
	collector := NewQuotasCollector(db, logger, resolver, defaults)
	defaults["share_groups"] = 999 // Caller mutation cannot affect a scrape.
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 20)
	projectIDs := []string{"p1", "idle", "user-only", "usage-only", "type-limit-only", "type-usage-only"}
	samples := make(map[string]float64)
	for _, family := range families {
		name := family.GetName()
		if value, ok := map[string]float64{"openstack_sharev2_quota_up": 1, "openstack_sharev2_quota_skipped_records": 0}[name]; ok {
			require.Len(t, family.Metric, 1)
			require.Empty(t, family.Metric[0].Label)
			require.Equal(t, value, family.Metric[0].GetGauge().GetValue())
			continue
		}
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			require.Contains(t, projectIDs, labels["tenant_id"])
			require.Contains(t, labels, "domain_id")
			switch labels["tenant_id"] {
			case "p1":
				require.Equal(t, "partner", labels["tenant"])
				require.Equal(t, "d1", labels["domain_id"])
			case "idle":
				require.Equal(t, "idle-partner", labels["tenant"])
				require.Equal(t, "d2", labels["domain_id"])
			default:
				require.Equal(t, labels["tenant_id"], labels["tenant"])
				require.Empty(t, labels["domain_id"])
			}
			if strings.HasPrefix(name, "openstack_sharev2_share_type_quota_") {
				require.Len(t, labels, 6)
				require.Equal(t, map[string]string{"t1": "gold", "t2": "silver"}[labels["share_type"]], labels["share_type_name"])
			} else {
				require.Len(t, labels, 4)
			}
			key := strings.Join([]string{name, labels["tenant_id"], labels["share_type"], labels["type"]}, "/")
			require.NotContains(t, samples, key)
			samples[key] = metric.GetGauge().GetValue()
		}
	}
	effective := upstreamQuotaDefaults()
	effective["shares"], effective["snapshot_gigabytes"], effective["backups"], effective["share_groups"] = 777, 555, -1, 23
	projectLimits := map[string]int32{"shares": 0, "gigabytes": -1, "snapshots": -1, "per_share_gigabytes": 64}
	expectedCount := 0
	check := func(name, pid, tid, kind string, value float64) {
		t.Helper()
		if strings.HasSuffix(name, "gigabytes") {
			name = strings.TrimSuffix(name, "gigabytes") + "bytes"
			if kind != "limit" || value != -1 {
				value *= 1 << 30
			}
		}
		key := strings.Join([]string{name, pid, tid, kind}, "/")
		require.Contains(t, samples, key)
		require.Equal(t, value, samples[key], key)
		expectedCount++
	}
	for _, pid := range projectIDs {
		for i, r := range manilaQuotaResources {
			limit := effective[r.name]
			if v, ok := projectLimits[r.name]; pid == "p1" && ok {
				limit = v
			}
			name := "openstack_sharev2_quota_" + r.name
			check(name, pid, "", "limit", float64(limit))
			if !r.limitOnly {
				used, reserved := float64(0), float64(0)
				if pid == "p1" {
					used, reserved = 4000000000+float64(i), float64(i+3)
				}
				if pid == "usage-only" && r.name == "shares" {
					used, reserved = 4, 2
				}
				check(name, pid, "", "in_use", used)
				check(name, pid, "", "reserved", reserved)
			}
		}
	}
	for _, pair := range [][2]string{{"p1", "t1"}, {"p1", "t2"}, {"type-limit-only", "t1"}, {"type-usage-only", "t2"}} {
		for i, r := range manilaQuotaResources {
			if !r.shareType {
				continue
			}
			pid, tid := pair[0], pair[1]
			limit := effective[r.name]
			if v, ok := projectLimits[r.name]; pid == "p1" && ok {
				limit = v
			}
			if pid == "p1" && tid == "t1" {
				if v, ok := map[string]int32{"shares": 5, "gigabytes": -1, "snapshots": 0}[r.name]; ok {
					limit = v
				}
			}
			if pid == "type-limit-only" && r.name == "shares" {
				limit = -1
			}
			used, reserved := float64(0), float64(0)
			if pid == "p1" && tid == "t1" {
				used, reserved = float64(i+10), 2
			}
			if pid == "p1" && tid == "t2" && r.name == "shares" {
				used, reserved = 6, 1
			}
			if pid == "type-usage-only" && r.name == "shares" {
				used, reserved = 3, 1
			}
			name := "openstack_sharev2_share_type_quota_" + r.name
			check(name, pid, tid, "limit", float64(limit))
			check(name, pid, tid, "in_use", used)
			check(name, pid, tid, "reserved", reserved)
		}
	}
	require.Len(t, samples, expectedCount) // No per-share usage or extra scopes.
	require.NoError(t, mock.ExpectationsWereMet())
	require.NoError(t, metaMock.ExpectationsWereMet())
}

func TestHybridQuotaCoverage(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	metaDB, metaMock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = metaDB.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	metaMock.ExpectQuery(regexp.QuoteMeta(keystonedb.ListProjects)).WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "description", "enabled", "domain_id", "parent_id", "is_domain", "tags"}).
			AddRow("idle", "Idle Project", "", 1, "domain", "", 0, ""))
	rows := emptyQuotaRows()
	rows[0].AddRow("shares", 80)
	rows[1].AddRow("p1", "shares", 20)
	rows[2].AddRow("default-only", "user", "shares", 2)
	rows[3].AddRow("p1", "user", "shares", 7, 3)
	rows[4].AddRow("p1", "gold", "Gold", "shares", 0).
		AddRow("p1", "gold", "Gold", "snapshots", nil).
		AddRow("p1", "silver", "", "shares", -1).
		AddRow("default-only", "gold", "Gold", "shares", nil).
		AddRow("p1", "invalid", nil, "shares", -2).
		AddRow("p1", "ambiguous", nil, "shares", 5).
		AddRow("p1", "ambiguous", nil, "shares", nil)
	rows[5].AddRow("p1", "usage", "Usage", nil, "shares", 4, 2).
		AddRow("p1", "usage", "Usage", "broken", "shares", nil, -1).
		AddRow("p2", "unnamed", nil, nil, "shares", 0, 0).
		AddRow("p1", "null-accounting", nil, nil, "shares", nil, nil).
		AddRow("p1", "partial-accounting", nil, nil, "shares", 3, nil).
		AddRow("p1", "unsupported", nil, nil, "encryption_keys", 5, 0).
		AddRow("p1", "", nil, nil, "shares", 4, 2)
	expectQuotaRows(mock, rows)
	mock.ExpectQuery(regexp.QuoteMeta(maniladb.ShareGetInventory)).WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "project_id", "size", "share_proto", "status", "share_type", "share_type_name", "availability_zone"}).
			AddRow("share-1", "one", "p1", 7, "NFS", "available", "gold", "Gold", "az").
			AddRow("share-2", "two", "p2", 0, "NFS", nil, "", "", ""))
	resolver := project.NewResolver(logger, keystonedb.New(metaDB), time.Hour)
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewSharesCollector(db, logger), NewQuotasCollector(db, logger, resolver, nil))
	mock.MatchExpectationsInOrder(false) // Inventory and quota collection can run concurrently.
	families, err := reg.Gather()
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	require.NoError(t, metaMock.ExpectationsWereMet())

	projectCounts, typeCounts := map[string]int{}, map[[2]string]int{}
	samples := map[string]float64{}
	projectSeries, typeSeries, legacySeries := 0, 0, 0
	for _, family := range families {
		name := strings.TrimPrefix(family.GetName(), "openstack_sharev2_")
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			pid, tid := labels["tenant_id"], labels["share_type"]
			switch {
			case name == "share_gb":
				legacySeries++
				continue
			case name == "quota_up", name == "quota_skipped_records":
			case strings.HasPrefix(name, "quota_"):
				projectSeries++
				projectCounts[pid]++
				if pid == "idle" {
					require.Equal(t, "Idle Project", labels["tenant"])
					require.Equal(t, "domain", labels["domain_id"])
				}
			case strings.HasPrefix(name, "share_type_quota_"):
				typeSeries++
				typeCounts[[2]string{pid, tid}]++
				require.Contains(t, labels, "share_type_name")
				require.Equal(t, map[string]string{"gold": "Gold", "usage": "Usage"}[tid], labels["share_type_name"])
			default:
				continue
			}
			key := strings.Join([]string{name, pid, tid, labels["type"]}, "/")
			require.NotContains(t, samples, key)
			samples[key] = metric.GetGauge().GetValue()
		}
	}
	t.Logf("project quota series=%d, share-type quota series=%d, total quota series=%d, legacy inventory series=%d",
		projectSeries, typeSeries, projectSeries+typeSeries, legacySeries)
	require.Equal(t, map[string]int{"idle": 34, "default-only": 34, "p1": 34, "p2": 34}, projectCounts)
	require.Equal(t, map[[2]string]int{
		{"p1", "gold"}: 17, {"p1", "silver"}: 18, {"p1", "usage"}: 17, {"p2", "unnamed"}: 18,
		{"p1", "partial-accounting"}: 17,
	}, typeCounts)
	require.Equal(t, 2, legacySeries)
	requireQuotaSamples(t, samples, map[string]float64{
		"quota_up///": 1, "quota_skipped_records///": 8,
		"quota_shares/idle//limit": 80, "quota_shares/default-only//limit": 80,
		"quota_shares/p1//in_use": 7, "quota_shares/p1//reserved": 3,
		"quota_shares/p2//in_use": 0, "quota_shares/p2//reserved": 0,
		"share_type_quota_shares/p1/gold/limit": 0, "share_type_quota_shares/p1/silver/limit": -1,
		"share_type_quota_shares/p1/usage/limit": 20, "share_type_quota_shares/p1/usage/reserved": 1,
		"share_type_quota_shares/p1/partial-accounting/in_use": 3,
		"share_type_quota_shares/p2/unnamed/limit":             80,
		"share_type_quota_shares/p2/unnamed/in_use":            0, "share_type_quota_shares/p2/unnamed/reserved": 0,
	})
	require.NotContains(t, samples, "share_type_quota_snapshots/p1/gold/limit")
	require.NotContains(t, samples, "share_type_quota_shares/p1/usage/in_use")
	require.NotContains(t, samples, "share_type_quota_shares/p1/partial-accounting/reserved")
}

func TestShareTypeQuotaPartialAccounting(t *testing.T) {
	const gib = 1 << 30
	for _, tc := range []struct {
		name          string
		usage, limits [][]driver.Value
		skipped       int
		qualifies     bool
		values        map[string]float64
		omitted       []string
	}{
		{
			name: "in use only", usage: [][]driver.Value{{"shares", 3, nil}}, skipped: 1, qualifies: true,
			values: map[string]float64{"shares/in_use": 3}, omitted: []string{"shares/reserved"},
		},
		{
			name: "reserved only", usage: [][]driver.Value{{"shares", nil, 2}}, skipped: 1, qualifies: true,
			values: map[string]float64{"shares/reserved": 2}, omitted: []string{"shares/in_use"},
		},
		{
			name: "recorded zero in use", usage: [][]driver.Value{{"shares", 0, nil}}, skipped: 1, qualifies: true,
			omitted: []string{"shares/reserved"},
		},
		{
			name: "recorded zero reserved", usage: [][]driver.Value{{"shares", nil, 0}}, skipped: 1, qualifies: true,
			omitted: []string{"shares/in_use"},
		},
		{
			name: "both invalid", usage: [][]driver.Value{{"shares", nil, nil}}, skipped: 1,
		},
		{
			name: "trustworthy components on different resources", usage: [][]driver.Value{{"shares", 3, nil}, {"gigabytes", nil, 2}},
			skipped: 2, qualifies: true, values: map[string]float64{"shares/in_use": 3, "bytes/reserved": 2 * gib},
			omitted: []string{"shares/reserved", "bytes/in_use"},
		},
		{
			name: "one sibling invalidates both", usage: [][]driver.Value{{"shares", 4, 1}, {"shares", nil, nil}}, skipped: 1,
		},
		{
			name: "separate siblings invalidate both", usage: [][]driver.Value{{"shares", 4, 1}, {"shares", nil, 1}, {"shares", 1, nil}},
			skipped: 2,
		},
		{
			name:    "separate siblings with trustworthy accounting on another resource",
			usage:   [][]driver.Value{{"shares", 4, 1}, {"shares", nil, 1}, {"shares", 1, nil}, {"snapshots", nil, 2}},
			skipped: 3, qualifies: true, values: map[string]float64{"snapshots/reserved": 2},
			omitted: []string{"shares/in_use", "shares/reserved", "snapshots/in_use"},
		},
		{
			name: "partial accounting and explicit limit", usage: [][]driver.Value{{"shares", 3, nil}}, limits: [][]driver.Value{{"gigabytes", 10}},
			skipped: 1, qualifies: true, values: map[string]float64{"shares/in_use": 3, "bytes/limit": 10 * gib},
			omitted: []string{"shares/reserved"},
		},
		{
			name: "valid accounting and sticky invalid duplicate limit", usage: [][]driver.Value{{"shares", 1, 1}},
			limits: [][]driver.Value{{"shares", 5}, {"shares", nil}}, skipped: 1, qualifies: true,
			values: map[string]float64{"shares/in_use": 1, "shares/reserved": 1}, omitted: []string{"shares/limit"},
		},
		{
			name: "sticky invalid duplicate limit alone", limits: [][]driver.Value{{"shares", 5}, {"shares", -5}}, skipped: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil))
			want := map[string]float64{}
			if tc.qualifies {
				for resource, limit := range map[string]float64{
					"shares": 50, "bytes": 1000 * gib, "snapshots": 50,
					"snapshot_bytes": 1000 * gib, "share_replicas": 100, "replica_bytes": 1000 * gib,
				} {
					want[resource+"/limit"] = limit
					want[resource+"/in_use"] = 0
					want[resource+"/reserved"] = 0
				}
				for sample, value := range tc.values {
					want[sample] = value
				}
				for _, sample := range tc.omitted {
					delete(want, sample)
				}
			}
			for _, reverse := range []bool{false, true} {
				limits, usage := slices.Clone(tc.limits), slices.Clone(tc.usage)
				if reverse {
					slices.Reverse(limits)
					slices.Reverse(usage)
				}
				rows := emptyQuotaRows()
				for _, row := range limits {
					rows[4].AddRow("p", "t", "Gold", row[0], row[1])
				}
				for _, row := range usage {
					rows[5].AddRow("p", "t", "Gold", nil, row[0], row[1], row[2])
				}
				expectQuotaRows(mock, rows)
				families, err := reg.Gather()
				require.NoError(t, err)
				require.NoError(t, mock.ExpectationsWereMet())
				samples := quotaSamples(t, families)
				requireQuotaSamples(t, samples, map[string]float64{
					"quota_up///": 1, "quota_skipped_records///": float64(tc.skipped),
					"quota_shares/p//limit": 50, "quota_shares/p//in_use": 0, "quota_shares/p//reserved": 0,
				})
				const prefix = "share_type_quota_"
				typed := map[string]float64{}
				for key, value := range samples {
					if family, ok := strings.CutPrefix(key, prefix); ok {
						resource, scope, _ := strings.Cut(family, "/")
						kind, ok := strings.CutPrefix(scope, "p/t/")
						require.True(t, ok, key)
						typed[resource+"/"+kind] = value
					} else if !strings.HasSuffix(key, "///") {
						require.Contains(t, key, "/p//")
					}
				}
				for _, family := range families {
					for _, metric := range family.Metric {
						for _, label := range metric.Label {
							switch label.GetName() {
							case "domain_id":
								require.Empty(t, label.GetValue())
							case "share_type_name":
								require.Equal(t, "Gold", label.GetValue())
							}
						}
					}
				}
				require.Equal(t, want, typed, "reversed rows: %t", reverse)
				require.Len(t, samples, 34+2+len(want))
				t.Logf("reversed=%t project samples=34 typed samples=%d skipped=%d", reverse, len(typed), tc.skipped)
			}
		})
	}
}

func TestQuotasCollectorFailures(t *testing.T) {
	for index := range quotaQueries {
		for _, scenario := range []string{"query error", "scan error", "iteration error", "timeout"} {
			t.Run(quotaQueries[index].columns[0]+"/"+strings.Fields(quotaQueries[index].query)[2]+"/"+scenario, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				rows := emptyQuotaRows()
				rows[1].AddRow("p", "shares", 1)
				for i := 0; i < index; i++ {
					mock.ExpectQuery(regexp.QuoteMeta(quotaQueries[i].query)).WillReturnRows(rows[i])
				}
				query := mock.ExpectQuery(regexp.QuoteMeta(quotaQueries[index].query))
				switch scenario {
				case "query error":
					query.WillReturnError(errors.New("mysql://private-user:secret@private-host/db"))
				case "scan error":
					query.WillReturnRows(sqlmock.NewRows([]string{"wrong_columns"}).AddRow("bad"))
				case "iteration error":
					rows := sqlmock.NewRows([]string{"wrong_columns"}).AddRow("bad").RowError(0, sql.ErrConnDone)
					query.WillReturnRows(rows)
				case "timeout":
					query.WillDelayFor(3 * time.Second).WillReturnRows(rows[index])
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logs, nil))
				reg := prometheus.NewPedanticRegistry()
				timeout := 5 * time.Second
				if scenario == "timeout" {
					timeout = time.Second
				}
				reg.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil, timeout))
				// Retained Manila inventory succeeds independently of quota failure.
				mock.ExpectQuery(regexp.QuoteMeta(maniladb.ShareGetInventory)).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "project_id", "size", "share_proto", "status", "share_type", "share_type_name", "availability_zone"}))
				reg.MustRegister(NewSharesCollector(db, logger))
				mock.MatchExpectationsInOrder(false) // Prometheus runs collectors concurrently.
				healthy := prometheus.NewGauge(prometheus.GaugeOpts{Name: "openstack_nova_up", Help: "up"})
				healthy.Set(1)
				reg.MustRegister(healthy)
				response := httptest.NewRecorder()
				promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
				require.Equal(t, http.StatusOK, response.Code)
				require.Contains(t, response.Body.String(), "openstack_sharev2_quota_up 0\n")
				require.Contains(t, response.Body.String(), "openstack_sharev2_up 1\n")
				require.Contains(t, response.Body.String(), "openstack_sharev2_shares_counter 0\n")
				require.Contains(t, response.Body.String(), "openstack_nova_up 1\n")
				require.NotContains(t, response.Body.String(), "openstack_sharev2_quota_skipped_records")
				require.NotContains(t, response.Body.String(), "openstack_sharev2_quota_shares")
				require.NotContains(t, response.Body.String(), "openstack_sharev2_share_type_quota_")
				require.Contains(t, logs.String(), "Failed to collect manila quotas")
				require.NotContains(t, logs.String(), "secret")
				require.NotContains(t, logs.String(), "private-host")
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}

func TestQuotasCollectorEmptyAndInvalidDefaults(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		defaults := QuotaDefaults{}
		if !invalid {
			defaults = nil
			expectQuotaRows(mock, emptyQuotaRows())
		}
		reg := prometheus.NewPedanticRegistry()
		reg.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), defaults))
		families, err := reg.Gather()
		require.NoError(t, err)
		samples := quotaSamples(t, families)
		if invalid {
			require.Equal(t, map[string]float64{"quota_up///": 0}, samples)
		} else {
			require.Equal(t, map[string]float64{"quota_up///": 1, "quota_skipped_records///": 0}, samples)
		}
		require.NoError(t, mock.ExpectationsWereMet())
		mock.ExpectClose()
		require.NoError(t, db.Close())
	}
}

func TestQuotaConnectionFailureAndTimeoutConfig(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	resolver := project.NewResolver(logger, nil, 0)
	reg := prometheus.NewPedanticRegistry()
	RegisterCollectors(reg, "unsupported://private-user:secret@private-host/db", resolver, nil, logger, 0)
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 2)
	for _, f := range families {
		require.Contains(t, []string{"openstack_sharev2_up", "openstack_sharev2_quota_up"}, f.GetName())
		require.EqualValues(t, 0, f.Metric[0].GetGauge().GetValue())
	}
	require.NotContains(t, logs.String(), "secret")
	require.NotContains(t, logs.String(), "private-host")
	require.Equal(t, 5*time.Second, NewQuotasCollector(nil, logger, resolver, nil).queryTimeout)
	require.Equal(t, 5*time.Second, NewQuotasCollector(nil, logger, resolver, nil, -time.Second).queryTimeout)
	require.Equal(t, time.Second, NewQuotasCollector(nil, logger, resolver, nil, time.Second).queryTimeout)
	reg = prometheus.NewPedanticRegistry()
	RegisterCollectors(reg, "", resolver, nil, logger, 0)
	families, err = reg.Gather()
	require.NoError(t, err)
	require.Empty(t, families)
}

func TestQuotasConcurrentScrapes(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	mock.MatchExpectationsInOrder(false)
	for range 4 {
		expectQuotaRows(mock, emptyQuotaRows())
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, err := reg.Gather()
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotaErrorLogging(t *testing.T) {
	for _, tc := range []struct {
		err            error
		classification string
	}{
		{fmt.Errorf("private-password: %w", context.DeadlineExceeded), "deadline exceeded"},
		{fmt.Errorf("private-password: %w", context.Canceled), "canceled"},
		{&mysql.MySQLError{Number: 1045, Message: "private-password"}, "mysql_error_code=1045"},
	} {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		c := NewQuotasCollector(nil, logger, project.NewResolver(logger, nil, 0), nil)
		ch := make(chan prometheus.Metric, 1)
		c.fail(ch, "query", tc.err)
		require.Len(t, ch, 1)
		require.Contains(t, logs.String(), tc.classification)
		require.NotContains(t, logs.String(), "private-password")
	}
}

// Invalid persisted values suppress only limits that depend on them.
func TestQuotasRejectInvalidRecordedLimits(t *testing.T) {
	for _, index := range []int{0, 1, 4} {
		for _, value := range []any{nil, -2} {
			t.Run(fmt.Sprintf("query=%d/value=%v", index, value), func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				t.Cleanup(func() { _ = db.Close() })
				rows := emptyQuotaRows()
				rows[0].AddRow("snapshots", 0).AddRow("gigabytes", -1)
				rows[1].AddRow("healthy", "shares", 23)
				rows[3].AddRow("healthy", nil, "shares", 7, 2).
					AddRow("affected", nil, "shares", 3, 1).
					AddRow("inheriting", nil, "shares", 2, -1)
				rows[4].AddRow("healthy", "gold", "gold", "shares", 11).
					AddRow("affected", "silver", "silver", "shares", 9)
				rows[5].AddRow("healthy", "gold", "gold", nil, "shares", 4, 1).
					AddRow("affected", "gold", "gold", nil, "shares", 1, -1)
				switch index {
				case 0:
					rows[0].AddRow("shares", value)
				case 1:
					rows[1].AddRow("affected", "shares", value)
				case 4:
					rows[4].AddRow("affected", "gold", "gold", "shares", value)
				}
				expectQuotaRows(mock, rows)
				logger := slog.New(slog.NewTextHandler(io.Discard, nil))
				reg := prometheus.NewPedanticRegistry()
				reg.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil))
				families, err := reg.Gather()
				require.NoError(t, err)
				samples := quotaSamples(t, families)
				requireQuotaSamples(t, samples, map[string]float64{
					"quota_up///": 1, "quota_skipped_records///": 1,
					"quota_shares/healthy//limit": 23, "quota_shares/healthy//in_use": 7, "quota_shares/healthy//reserved": 2,
					"share_type_quota_shares/healthy/gold/limit": 11, "share_type_quota_shares/healthy/gold/in_use": 4, "share_type_quota_shares/healthy/gold/reserved": 1,
					"quota_shares/affected//in_use": 3, "quota_shares/affected//reserved": 1,
					"share_type_quota_shares/affected/gold/in_use": 1, "share_type_quota_shares/affected/gold/reserved": -1,
					"share_type_quota_shares/affected/silver/limit": 9,
					"quota_shares/inheriting//in_use":               2, "quota_shares/inheriting//reserved": -1,
					"quota_snapshots/affected//limit": 0, "quota_bytes/affected//limit": -1,
					"quota_backups/affected//limit": 10, "share_type_quota_snapshots/affected/gold/limit": 0,
				})
				require.NotContains(t, samples, "share_type_quota_shares/affected/gold/limit")
				wantCount := 3*34 + 3*18 + 2 - 1
				if index == 0 {
					require.NotContains(t, samples, "quota_shares/inheriting//limit")
					wantCount -= 2
				} else {
					requireQuotaSamples(t, samples, map[string]float64{"quota_shares/inheriting//limit": 50})
				}
				if index == 0 || index == 1 {
					require.NotContains(t, samples, "quota_shares/affected//limit")
					if index == 1 {
						wantCount--
					}
				} else {
					requireQuotaSamples(t, samples, map[string]float64{"quota_shares/affected//limit": 50})
				}
				require.Len(t, samples, wantCount)
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}

func quotaSamples(t *testing.T, families []*dto.MetricFamily) map[string]float64 {
	t.Helper()
	samples := map[string]float64{}
	for _, family := range families {
		name := strings.TrimPrefix(family.GetName(), "openstack_sharev2_")
		require.Equal(t, dto.MetricType_GAUGE, family.GetType(), name)
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if name == "quota_up" || name == "quota_skipped_records" {
				require.Len(t, family.Metric, 1)
				require.Empty(t, labels)
			} else {
				require.Contains(t, labels, "domain_id")
				require.Equal(t, labels["tenant_id"], labels["tenant"])
				require.NotEmpty(t, labels["tenant_id"])
				require.Contains(t, []string{"limit", "in_use", "reserved"}, labels["type"])
				if strings.HasPrefix(name, "share_type_quota_") {
					require.Len(t, labels, 6)
					require.NotEmpty(t, labels["share_type"])
					require.Contains(t, labels, "share_type_name")
				} else {
					require.Len(t, labels, 4)
				}
			}
			key := strings.Join([]string{name, labels["tenant_id"], labels["share_type"], labels["type"]}, "/")
			require.NotContains(t, samples, key)
			require.NotNil(t, metric.Gauge)
			samples[key] = metric.GetGauge().GetValue()
		}
	}
	return samples
}

func requireQuotaSamples(t *testing.T, samples, expected map[string]float64) {
	t.Helper()
	for key, value := range expected {
		require.Contains(t, samples, key)
		require.Equal(t, value, samples[key], key)
	}
}

// Keep the public contract independent of the collector's resource table.
func TestQuotasMetricContracts(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	for range 2 {
		rows := emptyQuotaRows()
		rows[1].AddRow("p", "shares", 20)
		rows[4].AddRow("p", "t", "gold", "shares", 10)
		expectQuotaRows(mock, rows)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil))
	names := []string{
		"quota_shares", "quota_bytes", "quota_snapshots", "quota_snapshot_bytes",
		"quota_share_networks", "quota_share_replicas", "quota_replica_bytes",
		"quota_share_groups", "quota_share_group_snapshots", "quota_backups",
		"quota_backup_bytes", "quota_per_share_bytes",
		"share_type_quota_shares", "share_type_quota_bytes", "share_type_quota_snapshots",
		"share_type_quota_snapshot_bytes", "share_type_quota_share_replicas", "share_type_quota_replica_bytes",
		"quota_up", "quota_skipped_records",
	}
	for range 2 {
		families, err := registry.Gather()
		require.NoError(t, err)
		gotNames := make([]string, 0, len(families))
		for _, family := range families {
			name := strings.TrimPrefix(family.GetName(), "openstack_sharev2_")
			gotNames = append(gotNames, name)
			require.Equal(t, dto.MetricType_GAUGE, family.GetType(), name)
			if value, ok := map[string]float64{"quota_up": 1, "quota_skipped_records": 0}[name]; ok {
				require.Len(t, family.Metric, 1)
				require.Empty(t, family.Metric[0].Label)
				require.Equal(t, value, family.Metric[0].GetGauge().GetValue())
				continue
			}
			labels := []string{"tenant", "tenant_id", "domain_id", "type"}
			if strings.HasPrefix(name, "share_type_") {
				labels = append(labels, "share_type", "share_type_name")
			}
			var states []string
			for _, metric := range family.Metric {
				var keys []string
				for _, label := range metric.Label {
					keys = append(keys, label.GetName())
					if label.GetName() == "type" {
						states = append(states, label.GetValue())
					}
				}
				require.ElementsMatch(t, labels, keys, name)
				require.NotNil(t, metric.Gauge)
			}
			if name == "quota_per_share_bytes" {
				require.Equal(t, []string{"limit"}, states)
			} else {
				require.ElementsMatch(t, []string{"limit", "in_use", "reserved"}, states, name)
			}
		}
		require.ElementsMatch(t, names, gotNames)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotasRawAccounting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typeName driver.Value
	}{
		{"named type", "gold"},
		{"empty name", ""},
		{"SQL NULL name", nil}, // Active unnamed, deleted and missing names have the same query representation.
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			registry := prometheus.NewPedanticRegistry()
			registry.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil))
			var previous map[string]float64
			for scrape := range 3 {
				// These are individual raw rows returned by the released queries.
				data := [][][]driver.Value{
					{{"shares", 80}},
					{{"p", "shares", 20}},
					{{"p", "u1", "shares", 1}, {"user-only", "u2", "shares", 1}},
					{
						{"p", "u1", "shares", 2, 1}, {"p", "u2", "shares", 3, 2}, {"p", nil, "shares", -7, -5},
						{"p", "u1", "gigabytes", 2147483647, -2147483648}, {"p", "u2", "gigabytes", 2147483647, -2147483648},
						{"p", "u1", "snapshots", nil, 5}, {"p", "u2", "snapshots", -3, 0},
						{"p", nil, "backups", nil, nil}, {"null-only", nil, "backups", nil, nil},
						{"p", nil, "share_groups", 0, 0},
					},
					{{"p", "t", tc.typeName, "shares", 10}},
					{
						{"p", "t", tc.typeName, "u1", "shares", 4, 2}, {"p", "t", tc.typeName, "u2", "shares", -1, nil},
						{"p", "t", tc.typeName, nil, "shares", 0, -3},
						{"p", "t", tc.typeName, "u1", "gigabytes", 2147483647, -2147483648},
						{"p", "t", tc.typeName, "u2", "gigabytes", 2147483647, -2147483648},
						{"p", "t", tc.typeName, nil, "snapshots", nil, nil},
					},
				}
				if scrape == 2 {
					data[3][5][3] = 2 // Repair the NULL snapshot usage.
					data[3][7][3], data[3][7][4] = 4, 0
					data[3][8][3], data[3][8][4] = 0, 0
					data[5][1][6] = 0
					data[5][5][5], data[5][5][6] = 0, 0
				}
				rows := emptyQuotaRows()
				for i, records := range data {
					if scrape == 1 {
						slices.Reverse(records)
					}
					for _, record := range records {
						rows[i].AddRow(record...)
					}
				}
				expectQuotaRows(mock, rows)
				families, err := registry.Gather()
				require.NoError(t, err)
				require.Len(t, families, 20)
				wantName, _ := tc.typeName.(string)
				nameLabel := "share_type_name"
				for _, family := range families {
					if strings.HasPrefix(family.GetName(), "openstack_sharev2_share_type_quota_") {
						for _, metric := range family.Metric {
							require.Contains(t, metric.Label, &dto.LabelPair{Name: &nameLabel, Value: &wantName})
						}
					}
				}
				samples := quotaSamples(t, families)
				requireQuotaSamples(t, samples, map[string]float64{
					"quota_up///":           1,
					"quota_shares/p//limit": 20, "quota_shares/p//in_use": -2, "quota_shares/p//reserved": -2,
					"quota_shares/user-only//limit": 80,
					"quota_bytes/p//in_use":         float64(4294967294) * (1 << 30), "quota_bytes/p//reserved": float64(-4294967296) * (1 << 30),
					"quota_snapshots/p//limit": 50, "quota_snapshots/p//reserved": 5,
					"quota_backups/p//limit": 10, "quota_backups/null-only//limit": 10,
					"quota_share_groups/p//in_use": 0, "quota_share_groups/p//reserved": 0,
					"quota_backups/user-only//in_use": 0, "quota_backups/user-only//reserved": 0,
					"share_type_quota_shares/p/t/limit": 10, "share_type_quota_shares/p/t/in_use": 3,
					"share_type_quota_bytes/p/t/in_use":   float64(4294967294) * (1 << 30),
					"share_type_quota_bytes/p/t/reserved": float64(-4294967296) * (1 << 30),
				})
				if scrape < 2 {
					requireQuotaSamples(t, samples, map[string]float64{"quota_skipped_records///": 5})
					for _, absent := range []string{
						"quota_snapshots/p//in_use", "quota_backups/p//in_use", "quota_backups/p//reserved",
						"quota_backups/null-only//in_use", "quota_backups/null-only//reserved",
						"share_type_quota_shares/p/t/reserved",
						"share_type_quota_snapshots/p/t/in_use", "share_type_quota_snapshots/p/t/reserved",
					} {
						require.NotContains(t, samples, absent)
					}
					require.Len(t, samples, 3*34+18+2-8)
					if scrape == 1 {
						require.Equal(t, previous, samples, "reversed rows changed accounting")
					}
					previous = samples
				} else {
					requireQuotaSamples(t, samples, map[string]float64{
						"quota_skipped_records///":  0,
						"quota_snapshots/p//in_use": -1, "quota_backups/p//in_use": 4, "quota_backups/p//reserved": 0,
						"quota_backups/null-only//in_use": 0, "quota_backups/null-only//reserved": 0,
						"share_type_quota_shares/p/t/reserved":  -1,
						"share_type_quota_snapshots/p/t/in_use": 0, "share_type_quota_snapshots/p/t/reserved": 0,
					})
					require.Len(t, samples, 3*34+18+2)
				}
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestQuotasCollectorNoUsableRecords(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil))
	rows := emptyQuotaRows()
	rows[0].AddRow("shares", nil)
	rows[4].AddRow("p", "", nil, "shares", 20)
	// An empty type ID can reach the collector. A NULL ID in this result
	// exercises the defensive boundary check; SQL selects it as project usage.
	rows[5].AddRow("p", "", nil, "u", "shares", nil, nil).
		AddRow("p", nil, nil, "u", "shares", 8, 1)
	expectQuotaRows(mock, rows)
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Equal(t, map[string]float64{"quota_up///": 0, "quota_skipped_records///": 4}, quotaSamples(t, families))

	// Even when every returned row is invalid, usable limits and unrelated
	// resources can remain after an identifiable accounting row is omitted.
	rows = emptyQuotaRows()
	rows[3].AddRow("p", nil, "shares", nil, nil)
	expectQuotaRows(mock, rows)
	families, err = reg.Gather()
	require.NoError(t, err)
	samples := quotaSamples(t, families)
	requireQuotaSamples(t, samples, map[string]float64{
		"quota_up///": 1, "quota_skipped_records///": 1,
		"quota_shares/p//limit": 50, "quota_backups/p//in_use": 0, "quota_backups/p//reserved": 0,
	})
	require.NotContains(t, samples, "quota_shares/p//in_use")
	require.NotContains(t, samples, "quota_shares/p//reserved")
	require.Len(t, samples, 34)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestQuotasUnnamedShareTypes(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(NewQuotasCollector(db, logger, project.NewResolver(logger, nil, 0), nil))
	rows := emptyQuotaRows()
	rows[1].AddRow("p", "shares", 20)
	// Project accounting covers the three types and two untyped shares.
	rows[3].AddRow("p", "u", "shares", 7, 3).AddRow("p", nil, "shares", 2, 0)
	rows[4].AddRow("p", "gone-1", nil, "shares", 8).AddRow("p", "gone-2", nil, "shares", 0)
	rows[5].AddRow("p", "active", "gold", "u", "shares", 4, 2).
		AddRow("p", "gone-1", nil, "u", "shares", 2, 1).
		AddRow("p", "gone-2", nil, "u", "shares", 1, 0)
	expectQuotaRows(mock, rows)
	families, err := reg.Gather()
	require.NoError(t, err)
	samples := quotaSamples(t, families)
	requireQuotaSamples(t, samples, map[string]float64{
		"quota_up///": 1, "quota_skipped_records///": 0,
		"quota_shares/p//limit": 20, "quota_shares/p//in_use": 9, "quota_shares/p//reserved": 3,
		"share_type_quota_shares/p/active/limit": 20, "share_type_quota_shares/p/active/in_use": 4, "share_type_quota_shares/p/active/reserved": 2,
		"share_type_quota_shares/p/gone-1/limit": 8, "share_type_quota_shares/p/gone-1/in_use": 2, "share_type_quota_shares/p/gone-1/reserved": 1,
		"share_type_quota_shares/p/gone-2/limit": 0, "share_type_quota_shares/p/gone-2/in_use": 1, "share_type_quota_shares/p/gone-2/reserved": 0,
	})
	require.Len(t, samples, 34+3*18+2)
	for _, family := range families {
		if strings.HasPrefix(family.GetName(), "openstack_sharev2_share_type_quota_") {
			for _, metric := range family.Metric {
				labels := map[string]string{}
				for _, label := range metric.Label {
					labels[label.GetName()] = label.GetValue()
				}
				require.Equal(t, map[string]string{"active": "gold", "gone-1": "", "gone-2": ""}[labels["share_type"]], labels["share_type_name"])
			}
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
