package nova

import (
	"bytes"
	"database/sql"
	"fmt"
	"log/slog"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"github.com/vexxhost/openstack_database_exporter/internal/collector/project"
	keystone "github.com/vexxhost/openstackdb/keystone/db"
	novaapi "github.com/vexxhost/openstackdb/nova/db/api"
	placement "github.com/vexxhost/openstackdb/placement/objects"
)

func TestQuotaAndLimitsCapacityBytes(t *testing.T) {
	for _, limits := range []bool{false, true} {
		for _, tc := range []struct {
			raw                int64
			failAllocationRead bool
		}{
			{-2, false}, {-1, false}, {0, false}, {1, false}, {20, false}, {2147483647, false},
			{20, true},
		} {
			raw := tc.raw
			t.Run(fmt.Sprintf("limits=%v/raw=%d/allocation_error=%v", limits, raw, tc.failAllocationRead), func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() {
					mock.ExpectClose()
					if err := db.Close(); err != nil {
						t.Errorf("close db: %v", err)
					}
				}()
				var logs bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError}))
				mock.ExpectQuery(regexp.QuoteMeta(keystone.ListProjects)).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "description", "enabled", "domain_id", "parent_id", "is_domain", "tags"}).
					AddRow("p", "project", "", true, "d", "", false, "").
					AddRow("other", "other-project", "", true, "other-domain", "", false, ""))
				resolver := project.NewResolver(logger, keystone.New(db), time.Hour)
				mock.ExpectQuery(regexp.QuoteMeta(novaapi.QuotaGetAll)).WillReturnRows(sqlmock.NewRows([]string{"id", "project_id", "resource", "hard_limit"}).AddRow(1, "p", "ram", raw))
				usage := raw
				if raw == 2147483647 {
					usage = 1 << 44
				}
				allocations := sqlmock.NewRows([]string{"project_id", "resource_type", "used"}).AddRow("p", "MEMORY_MB", usage).AddRow("p", "VCPU", 2)
				consumers := sqlmock.NewRows([]string{"project_id", "instance_count"}).AddRow("p", 3)
				defaults := sqlmock.NewRows([]string{"resource", "hard_limit"}).AddRow("ram_bytes", 123)
				if limits {
					mock.ExpectQuery(regexp.QuoteMeta(novaapi.QuotaClassGetDefaults)).WillReturnRows(defaults)
				}
				allocationQuery := mock.ExpectQuery(regexp.QuoteMeta(placement.GetAllocationsByProject))
				if tc.failAllocationRead {
					allocationQuery.WillReturnError(sql.ErrConnDone)
				} else {
					allocationQuery.WillReturnRows(allocations)
				}
				mock.ExpectQuery(regexp.QuoteMeta(placement.GetConsumerCountByProject)).WillReturnRows(consumers)
				if !limits {
					mock.ExpectQuery(regexp.QuoteMeta(novaapi.QuotaClassGetDefaults)).WillReturnRows(defaults)
				}
				reg := prometheus.NewPedanticRegistry()
				if limits {
					reg.MustRegister(&limitsCollectorWrapper{NewLimitsCollector(logger, nil, novaapi.New(db), placement.New(db), resolver)})
				} else {
					reg.MustRegister(&quotasCollectorWrapper{NewQuotasCollector(logger, nil, novaapi.New(db), placement.New(db), resolver)})
				}
				families, err := reg.Gather()
				require.NoError(t, err)
				wantVCPUs := 2.0
				if tc.failAllocationRead {
					require.Contains(t, logs.String(), sql.ErrConnDone.Error())
					usage, wantVCPUs = 0, 0
				} else {
					require.Empty(t, logs.String())
				}
				seen := map[string]int{}
				for _, f := range families {
					name := f.GetName()
					seen[name] = len(f.Metric)
					for _, m := range f.Metric {
						labels := map[string]string{}
						for _, l := range m.Label {
							labels[l.GetName()] = l.GetValue()
						}

						domain, projectID := "d", "p"
						limit, used, vcpus, instances := float64(raw), float64(usage), wantVCPUs, 3.0
						switch labels["tenant"] {
						case "project":
						case "other-project":
							domain, projectID = "other-domain", "other"
							limit, used, vcpus, instances = 51200, 0, 0, 0
						default:
							t.Fatalf("unexpected labels for %s: %v", name, labels)
						}
						require.Equal(t, domain, labels["domain_id"])
						require.Len(t, labels, 3)
						limitBytes := limit * (1 << 20)
						if limit == -1 {
							limitBytes = -1
						}
						usedBytes := used * (1 << 20)

						switch name {
						case "openstack_nova_quota_ram", "openstack_nova_quota_ram_bytes":
							help := "quota_ram"
							if name == "openstack_nova_quota_ram_bytes" {
								help = "RAM quota in bytes (source MiB multiplied by 2^20); -1 means unlimited only for limits."
								limit, used = limitBytes, usedBytes
							}
							require.Equal(t, help, f.GetHelp())
							require.Equal(t, dto.MetricType_GAUGE, f.GetType())
							require.NotNil(t, m.Gauge)
							want := map[string]float64{"limit": limit, "in_use": used, "reserved": 0}
							require.Contains(t, want, labels["type"])
							require.Equal(t, want[labels["type"]], m.GetGauge().GetValue())
						case "openstack_nova_limits_memory_max", "openstack_nova_limits_memory_max_bytes":
							help := "limits_memory_max"
							if name == "openstack_nova_limits_memory_max_bytes" {
								help = "Memory max in bytes (source MiB multiplied by 2^20); -1 means unlimited only for limits."
								limit = limitBytes
							}
							require.Equal(t, help, f.GetHelp())
							require.Equal(t, dto.MetricType_GAUGE, f.GetType())
							require.NotNil(t, m.Gauge)
							require.Equal(t, limit, m.GetGauge().GetValue())
							require.Equal(t, projectID, labels["tenant_id"])
						case "openstack_nova_limits_memory_used", "openstack_nova_limits_memory_used_bytes":
							help := "limits_memory_used"
							if name == "openstack_nova_limits_memory_used_bytes" {
								help = "Memory used in bytes from Placement allocations."
								used = usedBytes
							}
							require.Equal(t, help, f.GetHelp())
							require.Equal(t, dto.MetricType_GAUGE, f.GetType())
							require.NotNil(t, m.Gauge)
							require.Equal(t, used, m.GetGauge().GetValue())
							require.Equal(t, projectID, labels["tenant_id"])
						case "openstack_nova_quota_cores":
							require.Equal(t, map[string]float64{"limit": 20, "in_use": vcpus, "reserved": 0}[labels["type"]], m.GetGauge().GetValue())
						case "openstack_nova_quota_injected_file_content_bytes":
							require.Equal(t, map[string]float64{"limit": 10240, "in_use": 0, "reserved": 0}[labels["type"]], m.GetGauge().GetValue())
						case "openstack_nova_limits_vcpus_used":
							require.EqualValues(t, vcpus, m.GetGauge().GetValue())
						case "openstack_nova_limits_instances_used":
							require.EqualValues(t, instances, m.GetGauge().GetValue())
						}
					}
				}
				if limits {
					require.Equal(t, 2, seen["openstack_nova_limits_memory_max"])
					require.Equal(t, 2, seen["openstack_nova_limits_memory_max_bytes"])
					require.Equal(t, 2, seen["openstack_nova_limits_memory_used"])
					require.Equal(t, 2, seen["openstack_nova_limits_memory_used_bytes"])
				} else {
					require.Equal(t, 6, seen["openstack_nova_quota_ram"])
					require.Equal(t, 6, seen["openstack_nova_quota_ram_bytes"])
				}
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}
