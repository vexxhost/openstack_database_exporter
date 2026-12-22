package manila

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/vexxhost/openstack_database_exporter/internal/collector/project"
	maniladb "github.com/vexxhost/openstackdb/manila/db"
)

var manilaQuotaResources = []struct {
	name      string
	shareType bool
	limitOnly bool
}{
	{"shares", true, false},
	{"gigabytes", true, false},
	{"snapshots", true, false},
	{"snapshot_gigabytes", true, false},
	{"share_networks", false, false},
	{"share_replicas", true, false},
	{"replica_gigabytes", true, false},
	{"share_groups", false, false},
	{"share_group_snapshots", false, false},
	{"backups", false, false},
	{"backup_gigabytes", false, false},
	{"per_share_gigabytes", false, true},
}

const quotaQueryTimeout = 5 * time.Second

var quotaUpDesc = prometheus.NewDesc(
	prometheus.BuildFQName(Namespace, Subsystem, "quota_up"),
	"Whether Manila quota collection yielded usable data or a valid empty result (1), or failed (0).", nil, nil,
)

var quotaSkippedRecordsDesc = prometheus.NewDesc(
	prometheus.BuildFQName(Namespace, Subsystem, "quota_skipped_records"),
	"Number of invalid Manila quota query rows with data omitted during this collection.", nil, nil,
)

var manilaQuotaDescs, manilaShareTypeQuotaDescs = quotaDescriptions()

func quotaDescriptions() (map[string]*prometheus.Desc, map[string]*prometheus.Desc) {
	projects := make(map[string]*prometheus.Desc)
	shareTypes := make(map[string]*prometheus.Desc)
	for _, resource := range manilaQuotaResources {
		name := strings.ReplaceAll(resource.name, "gigabytes", "bytes")
		help := "quota_" + resource.name
		if strings.HasSuffix(resource.name, "gigabytes") {
			help = "Quota capacity in bytes (source GiB multiplied by 2^30); -1 means unlimited only for limits."
		}
		projects[resource.name] = prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, Subsystem, "quota_"+name),
			help,
			[]string{"tenant", "tenant_id", "domain_id", "type"}, nil,
		)
		if resource.shareType {
			if !strings.HasSuffix(resource.name, "gigabytes") {
				help = "share_type_quota_" + resource.name
			}
			shareTypes[resource.name] = prometheus.NewDesc(
				prometheus.BuildFQName(Namespace, Subsystem, "share_type_quota_"+name),
				help,
				[]string{"tenant", "tenant_id", "domain_id", "share_type", "share_type_name", "type"}, nil,
			)
		}
	}
	return projects, shareTypes
}

type quotaUsage struct {
	inUse, reserved                     int64
	inUseIncomplete, reservedIncomplete bool
}

// A missing limit inherits the lower-priority value. A present invalid limit
// blocks inheritance at this scope.
type quotaLimits map[string]sql.NullInt32

func (limits quotaLimits) record(resource string, value sql.NullInt32) bool {
	valid := value.Valid && value.Int32 >= -1
	if previous, exists := limits[resource]; !exists || previous.Valid {
		// If duplicate rows include an invalid value, the effective limit is
		// ambiguous regardless of their order.
		value.Valid = valid
		limits[resource] = value
	}
	return valid
}

func (limits quotaLimits) resolve(resource string, inherited sql.NullInt32) sql.NullInt32 {
	if value, exists := limits[resource]; exists {
		return value
	}
	return inherited
}

type quotaScope struct {
	limits        quotaLimits
	usage         map[string]quotaUsage
	shareTypeName string
}

func newQuotaScope() *quotaScope {
	return &quotaScope{limits: make(quotaLimits), usage: make(map[string]quotaUsage)}
}

func (scope *quotaScope) hasValidShareTypeRecords() bool {
	for _, limit := range scope.limits {
		if limit.Valid {
			return true
		}
	}
	// Only recorded resources are in the map. Missing rows may emit zero
	// for an eligible pair, but cannot establish eligibility.
	for _, usage := range scope.usage {
		if !usage.inUseIncomplete || !usage.reservedIncomplete {
			return true
		}
	}
	return false
}

func (scope *quotaScope) addUsage(resource string, inUse, reserved sql.NullInt32) bool {
	usage := scope.usage[resource]
	if inUse.Valid {
		usage.inUse += int64(inUse.Int32)
	} else {
		usage.inUseIncomplete = true
	}
	if reserved.Valid {
		usage.reserved += int64(reserved.Int32)
	} else {
		usage.reservedIncomplete = true
	}
	scope.usage[resource] = usage
	return inUse.Valid && reserved.Valid
}

type shareTypeKey struct{ projectID, shareTypeID string }

// QuotasCollector reports provisioned quota accounting, including outstanding
// reservations, as maintained by Manila's DbQuotaDriver. It does not measure
// physical backend consumption or combine user and share-type accounting.
type QuotasCollector struct {
	quotas          *maniladb.Queries
	logger          *slog.Logger
	projectResolver *project.Resolver
	defaults        QuotaDefaults
	queryTimeout    time.Duration
}

// NewQuotasCollector copies defaults and bounds all quota reads with a shared
// five-second deadline. A positive timeout overrides that deadline.
func NewQuotasCollector(db *sql.DB, logger *slog.Logger, resolver *project.Resolver, defaults QuotaDefaults, timeout ...time.Duration) *QuotasCollector {
	deadline := quotaQueryTimeout
	if len(timeout) > 0 && timeout[0] > 0 {
		deadline = timeout[0]
	}
	if defaults == nil {
		defaults = upstreamQuotaDefaults()
		logger.Warn("No Manila quota defaults supplied; assuming Manila 2025.2 upstream defaults")
	}
	copied := make(QuotaDefaults, len(defaults))
	for resource, value := range defaults {
		copied[resource] = value
	}
	return &QuotasCollector{
		quotas:          maniladb.New(db),
		logger:          logger.With("namespace", Namespace, "subsystem", Subsystem, "collector", "quotas"),
		projectResolver: resolver, defaults: copied, queryTimeout: deadline,
	}
}

func (c *QuotasCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- quotaUpDesc
	ch <- quotaSkippedRecordsDesc
	for _, desc := range manilaQuotaDescs {
		ch <- desc
	}
	for _, desc := range manilaShareTypeQuotaDescs {
		ch <- desc
	}
}

func (c *QuotasCollector) Collect(ch chan<- prometheus.Metric) {
	if err := c.defaults.Validate(); err != nil {
		c.fail(ch, "validate defaults", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.queryTimeout)
	defer cancel()
	defaults, err := c.quotas.QuotaClassGetDefault(ctx)
	if err != nil {
		c.fail(ch, "query default limits", err)
		return
	}
	limits, err := c.quotas.QuotaGetAllByProject(ctx)
	if err != nil {
		c.fail(ch, "query project limits", err)
		return
	}
	// Required for discovery of projects with only user-specific quota records.
	// Per-user enforcement limits are not exported or used as project limits.
	users, err := c.quotas.QuotaGetAllByProjectAndUser(ctx)
	if err != nil {
		c.fail(ch, "query user limits", err)
		return
	}
	usages, err := c.quotas.QuotaUsageGetAllByProject(ctx)
	if err != nil {
		c.fail(ch, "query project usage", err)
		return
	}
	typeLimits, err := c.quotas.QuotaGetAllByProjectAndShareType(ctx)
	if err != nil {
		c.fail(ch, "query share-type limits", err)
		return
	}
	typeUsages, err := c.quotas.QuotaUsageGetAllByProjectAndShareType(ctx)
	if err != nil {
		c.fail(ch, "query share-type usage", err)
		return
	}

	skipped := 0
	classLimits := make(quotaLimits)
	for _, row := range defaults {
		if !row.Resource.Valid || row.Resource.String == "" {
			skipped++
		} else if _, tracked := c.defaults[row.Resource.String]; tracked && !classLimits.record(row.Resource.String, row.HardLimit) {
			skipped++
		}
	}
	projects := make(map[string]*quotaScope)
	ensureProject := func(pid string) *quotaScope {
		if projects[pid] == nil {
			projects[pid] = newQuotaScope()
		}
		return projects[pid]
	}
	types := make(map[shareTypeKey]*quotaScope)
	ensureType := func(pid, tid string, name sql.NullString) *quotaScope {
		ensureProject(pid)
		key := shareTypeKey{pid, tid}
		if types[key] == nil {
			types[key] = newQuotaScope()
		}
		if name.Valid {
			types[key].shareTypeName = name.String
		}
		return types[key]
	}
	for _, row := range limits {
		if !row.ProjectID.Valid || row.ProjectID.String == "" {
			skipped++
			continue
		}
		scope := ensureProject(row.ProjectID.String)
		if !row.Resource.Valid || row.Resource.String == "" {
			skipped++
		} else if manilaQuotaDescs[row.Resource.String] != nil && !scope.limits.record(row.Resource.String, row.HardLimit) {
			skipped++
		}
	}
	// A user-only project must be visible, but user overrides never determine
	// its project limits. No per-user metric families are exported here.
	for _, row := range users {
		if row.ProjectID != "" {
			ensureProject(row.ProjectID)
		}
	}
	for _, row := range usages {
		if !row.ProjectID.Valid || row.ProjectID.String == "" {
			skipped++
			continue
		}
		// Project rows have no share-type scope. The two reads account for
		// the same allocations independently.
		scope := ensureProject(row.ProjectID.String)
		if !row.Resource.Valid || row.Resource.String == "" {
			skipped++
		} else if manilaQuotaDescs[row.Resource.String] != nil && row.Resource.String != "per_share_gigabytes" &&
			!scope.addUsage(row.Resource.String, row.InUse, row.Reserved) {
			skipped++
		}
	}
	for _, row := range typeLimits {
		if row.ProjectID == "" || row.ShareTypeID == "" {
			skipped++
			continue
		}
		scope := ensureType(row.ProjectID, row.ShareTypeID, row.ShareTypeName)
		if row.Resource == "" {
			skipped++
		} else if manilaShareTypeQuotaDescs[row.Resource] != nil && !scope.limits.record(row.Resource, row.HardLimit) {
			skipped++
		}
	}
	for _, row := range typeUsages {
		if !row.ProjectID.Valid || row.ProjectID.String == "" || !row.ShareTypeID.Valid || row.ShareTypeID.String == "" {
			skipped++
			continue
		}
		scope := ensureType(row.ProjectID.String, row.ShareTypeID.String, row.ShareTypeName)
		if !row.Resource.Valid || row.Resource.String == "" {
			skipped++
		} else if manilaShareTypeQuotaDescs[row.Resource.String] != nil && !scope.addUsage(row.Resource.String, row.InUse, row.Reserved) {
			skipped++
		}
	}
	projectLimit := func(scope *quotaScope, resource string) sql.NullInt32 {
		configured := sql.NullInt32{Int32: c.defaults[resource], Valid: true}
		return scope.limits.resolve(resource, classLimits.resolve(resource, configured))
	}
	metadata := c.projectResolver.AllProjects()
	for pid := range metadata {
		if pid != "" {
			ensureProject(pid)
		}
	}
	labels := func(pid string) []string {
		name, domain := pid, ""
		if info, ok := metadata[pid]; ok {
			if info.Name != "" {
				name = info.Name
			}
			domain = info.DomainID
		}
		return []string{name, pid, domain}
	}
	ids := make([]string, 0, len(projects))
	for pid := range projects {
		ids = append(ids, pid)
	}
	sort.Strings(ids)
	emitted := false
	for _, pid := range ids {
		scope := projects[pid]
		projectLabels := labels(pid)
		for _, resource := range manilaQuotaResources {
			limit := projectLimit(scope, resource.name)
			if emitQuota(ch, manilaQuotaDescs[resource.name], limit, scope.usage[resource.name], resource.limitOnly, strings.HasSuffix(resource.name, "gigabytes"), projectLabels) {
				emitted = true
			}
		}
	}
	keys := make([]shareTypeKey, 0, len(types))
	for key, scope := range types {
		if scope.hasValidShareTypeRecords() {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].projectID == keys[j].projectID {
			return keys[i].shareTypeID < keys[j].shareTypeID
		}
		return keys[i].projectID < keys[j].projectID
	})
	for _, key := range keys {
		scope := types[key]
		typeLabels := append(labels(key.projectID), key.shareTypeID, scope.shareTypeName)
		for _, resource := range manilaQuotaResources {
			if !resource.shareType {
				continue
			}
			limit := scope.limits.resolve(resource.name, projectLimit(projects[key.projectID], resource.name))
			if emitQuota(ch, manilaShareTypeQuotaDescs[resource.name], limit, scope.usage[resource.name], false, strings.HasSuffix(resource.name, "gigabytes"), typeLabels) {
				emitted = true
			}
		}
	}
	up := float64(1)
	if skipped > 0 {
		c.logger.Warn("Omitting invalid Manila quota data", "skipped_records", skipped)
	}
	if skipped > 0 && !emitted {
		up = 0
	}
	ch <- prometheus.MustNewConstMetric(quotaSkippedRecordsDesc, prometheus.GaugeValue, float64(skipped))
	ch <- prometheus.MustNewConstMetric(quotaUpDesc, prometheus.GaugeValue, up)
}

func emitQuota(ch chan<- prometheus.Metric, desc *prometheus.Desc, limit sql.NullInt32, usage quotaUsage, limitOnly, capacity bool, labels []string) bool {
	factor := float64(1)
	if capacity {
		factor = 1 << 30
	}
	if limit.Valid {
		limitValue := float64(limit.Int32)
		if limit.Int32 != -1 {
			limitValue *= factor
		}
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, limitValue, append(labels, "limit")...)
	}
	if limitOnly {
		return limit.Valid
	}
	if !usage.inUseIncomplete {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(usage.inUse)*factor, append(labels, "in_use")...)
	}
	if !usage.reservedIncomplete {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(usage.reserved)*factor, append(labels, "reserved")...)
	}
	return limit.Valid || !usage.inUseIncomplete || !usage.reservedIncomplete
}

// Emit no quota data on failure. Raw driver messages can expose credentials.
func (c *QuotasCollector) fail(ch chan<- prometheus.Metric, operation string, err error) {
	kind := fmt.Sprintf("%T", err)
	if errors.Is(err, context.DeadlineExceeded) {
		kind = "deadline exceeded"
	}
	if errors.Is(err, context.Canceled) {
		kind = "canceled"
	}
	attrs := []any{"operation", operation, "error_type", kind}
	var dbErr *mysql.MySQLError
	if errors.As(err, &dbErr) {
		attrs = append(attrs, "mysql_error_code", dbErr.Number)
	}
	c.logger.Error("Failed to collect manila quotas", attrs...)
	ch <- prometheus.MustNewConstMetric(quotaUpDesc, prometheus.GaugeValue, 0)
}
