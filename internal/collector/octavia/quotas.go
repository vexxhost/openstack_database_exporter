package octavia

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/vexxhost/openstack_database_exporter/internal/collector/project"
	octaviadb "github.com/vexxhost/openstackdb/octavia/db/repositories"
)

// Metric suffix -> Octavia quotas column and usage resource name.
var octaviaQuotaResources = []struct {
	metric string
	column string
}{
	{"loadbalancer", "load_balancer"},
	{"listener", "listener"},
	{"pool", "pool"},
	{"member", "member"},
	{"healthmonitor", "health_monitor"},
	{"l7policy", "l7policy"},
	{"l7rule", "l7rule"},
}

const quotaQueryTimeout = 5 * time.Second

var quotaUpDesc = prometheus.NewDesc(
	prometheus.BuildFQName(Namespace, Subsystem, "quota_up"),
	"Whether current Octavia limits and usable usage counts cover every observed project. Partial quota data may be available when zero.", nil, nil,
)

var recountUpDesc = prometheus.NewDesc(
	prometheus.BuildFQName(Namespace, Subsystem, "quota_usage_recount_up"),
	"Whether the latest completed Octavia quota usage recount succeeded.", nil, nil,
)
var recountTimestampDesc = prometheus.NewDesc(
	prometheus.BuildFQName(Namespace, Subsystem, "quota_usage_recount_last_success_timestamp_seconds"),
	"Unix timestamp of the latest successful Octavia quota usage recount.", nil, nil,
)

const recountCooldown = time.Minute
const recountMaxAge = 3 * time.Minute

// Maps in a completed result are immutable. A nil usage map denotes failure.
type recountResult struct {
	completed, lastSuccess time.Time
	known                  map[string]struct{}
	usage                  map[string]map[string]int64
}

var octaviaQuotaDescs map[string]*prometheus.Desc

func init() {
	octaviaQuotaDescs = make(map[string]*prometheus.Desc, len(octaviaQuotaResources))
	for _, r := range octaviaQuotaResources {
		octaviaQuotaDescs[r.metric] = prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, Subsystem, "quota_"+r.metric),
			"quota_"+r.metric,
			[]string{"tenant", "tenant_id", "domain_id", "type"},
			nil,
		)
	}
}

type quotaReader interface {
	GetAll(context.Context) ([]octaviadb.Quota, error)
	GetUsage(context.Context) ([]octaviadb.QuotaUsageGetAllRow, error)
}

// QuotasCollector emits limits and rebuilt object usage for every Octavia
// quota resource. Octavia does not expose reserved measurements here.
type QuotasCollector struct {
	mu              sync.Mutex
	running         bool
	result          recountResult
	quotas          quotaReader
	logger          *slog.Logger
	projectResolver *project.Resolver
	defaults        QuotaDefaults
	queryTimeout    time.Duration
}

// NewQuotasCollector uses a five-second timeout for each query unless the optional
// timeout is positive. Omitted or non-positive values use the default.
func NewQuotasCollector(db *sql.DB, logger *slog.Logger, projectResolver *project.Resolver, defaults QuotaDefaults, timeout ...time.Duration) *QuotasCollector {
	queryTimeout := quotaQueryTimeout
	if len(timeout) > 0 && timeout[0] > 0 {
		queryTimeout = timeout[0]
	}
	if defaults == nil {
		defaults = upstreamQuotaDefaults()
		logger.Warn("No Octavia quota defaults supplied; assuming Octavia 2025.2 upstream unlimited (-1) defaults")
	}
	copyDefaults := make(QuotaDefaults, len(defaults))
	for resource, value := range defaults {
		copyDefaults[resource] = value
	}
	return &QuotasCollector{
		quotas: octaviadb.NewQuotaRepository(db),
		logger: logger.With(
			"namespace", Namespace,
			"subsystem", Subsystem,
			"collector", "quotas",
		),
		projectResolver: projectResolver,
		defaults:        copyDefaults,
		queryTimeout:    queryTimeout,
	}
}

func (c *QuotasCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- quotaUpDesc
	ch <- recountUpDesc
	ch <- recountTimestampDesc
	for _, desc := range octaviaQuotaDescs {
		ch <- desc
	}
}

func (c *QuotasCollector) Collect(ch chan<- prometheus.Metric) {
	if err := c.defaults.Validate(); err != nil {
		c.fail(ch, "validate defaults", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.queryTimeout)
	limits, err := c.quotas.GetAll(ctx)
	cancel()
	if err != nil {
		c.fail(ch, "query limits", err)
		return
	}
	byProject := make(map[string]map[string]int32, len(limits))
	projects := make(map[string]struct{})
	for _, row := range limits {
		if row.ProjectID == "" {
			continue
		}
		projects[row.ProjectID] = struct{}{}
		byProject[row.ProjectID] = map[string]int32{
			"loadbalancer":  nullIntOrDefault(row.LoadBalancer, c.defaults["loadbalancer"]),
			"listener":      nullIntOrDefault(row.Listener, c.defaults["listener"]),
			"pool":          nullIntOrDefault(row.Pool, c.defaults["pool"]),
			"member":        nullIntOrDefault(row.Member, c.defaults["member"]),
			"healthmonitor": nullIntOrDefault(row.HealthMonitor, c.defaults["healthmonitor"]),
			"l7policy":      nullIntOrDefault(row.L7policy, c.defaults["l7policy"]),
			"l7rule":        nullIntOrDefault(row.L7rule, c.defaults["l7rule"]),
		}
	}
	metadata := c.projectResolver.AllProjects()
	for pid := range metadata {
		if pid != "" {
			projects[pid] = struct{}{}
		}
	}
	result, usable := c.recountView(projects)
	result.emitDiagnostics(ch)
	up := 0.0
	if usable {
		up = 1
	}
	ids := make([]string, 0, len(projects))
	for pid := range projects {
		ids = append(ids, pid)
	}
	if usable {
		for pid := range result.usage {
			if _, current := projects[pid]; !current {
				ids = append(ids, pid)
			}
		}
	}
	sort.Strings(ids)
	for _, pid := range ids {
		name, domain := pid, ""
		if info, ok := metadata[pid]; ok {
			if info.Name != "" {
				name = info.Name
			}
			domain = info.DomainID
		}
		_, known := result.known[pid]
		counts := result.usage[pid]
		covered := usable && (known || counts != nil)
		if !covered {
			up = 0
		}
		for _, resource := range octaviaQuotaResources {
			limit := c.defaults[resource.metric]
			if values := byProject[pid]; values != nil {
				limit = values[resource.metric]
			}
			desc := octaviaQuotaDescs[resource.metric]
			ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(limit), name, pid, domain, "limit")
			if covered {
				ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(counts[resource.column]), name, pid, domain, "in_use")
			}
		}
	}
	ch <- prometheus.MustNewConstMetric(quotaUpDesc, prometheus.GaugeValue, up)
}

// Capture the generation and reserve the single attempt under the same lock.
func (c *QuotasCollector) recountView(projects map[string]struct{}) (recountResult, bool) {
	c.mu.Lock()
	previous := c.result
	elapsed := time.Since(previous.completed)
	start := !c.running && (previous.completed.IsZero() || elapsed >= recountCooldown)
	if start {
		c.running = true
	}
	c.mu.Unlock()
	if start {
		go c.recount(projects)
	}
	return previous, previous.usage != nil && elapsed <= recountMaxAge
}

func (c *QuotasCollector) recount(projects map[string]struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), c.queryTimeout)
	defer cancel()
	rows, err := c.quotas.GetUsage(ctx)
	var usage map[string]map[string]int64
	if err != nil {
		c.logFailure("query usage", err)
	} else if usage, err = aggregateUsage(ctx, rows); err != nil {
		c.logFailure("validate usage", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	result := recountResult{completed: time.Now(), lastSuccess: c.result.lastSuccess}
	if err == nil {
		result.lastSuccess = result.completed
		result.known = projects
		result.usage = usage
	}
	c.result = result
	c.running = false
}

func aggregateUsage(ctx context.Context, rows []octaviadb.QuotaUsageGetAllRow) (map[string]map[string]int64, error) {
	usage := make(map[string]map[string]int64)
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		known := false
		for _, resource := range octaviaQuotaResources {
			if resource.column == row.Resource {
				known = true
				break
			}
		}
		if !known {
			return nil, errors.New("unknown resource identifier")
		}
		if !row.ProjectID.Valid || row.ProjectID.String == "" {
			continue
		}
		pid := row.ProjectID.String
		if usage[pid] == nil {
			usage[pid] = make(map[string]int64)
		}
		if row.InUse < 0 || usage[pid][row.Resource] > math.MaxInt64-row.InUse {
			return nil, errors.New("invalid usage count")
		}
		usage[pid][row.Resource] += row.InUse
	}
	return usage, ctx.Err()
}

func (r recountResult) emitDiagnostics(ch chan<- prometheus.Metric) {
	if !r.completed.IsZero() {
		up := 0.0
		if r.usage != nil {
			up = 1
		}
		ch <- prometheus.MustNewConstMetric(recountUpDesc, prometheus.GaugeValue, up)
	}
	if !r.lastSuccess.IsZero() {
		ch <- prometheus.MustNewConstMetric(recountTimestampDesc, prometheus.GaugeValue, float64(r.lastSuccess.UnixNano())/1e9)
	}
}

func (c *QuotasCollector) fail(ch chan<- prometheus.Metric, operation string, err error) {
	c.logFailure(operation, err)
	c.mu.Lock()
	result := c.result
	c.mu.Unlock()
	result.emitDiagnostics(ch)
	ch <- prometheus.MustNewConstMetric(quotaUpDesc, prometheus.GaugeValue, 0)
}

func (c *QuotasCollector) logFailure(operation string, err error) {
	// Driver error messages may contain connection strings, users or query data.
	// Record the operation and safe error classification rather than raw messages.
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
	c.logger.Error("Failed to collect octavia quotas", attrs...)
}

func nullIntOrDefault(value sql.NullInt32, fallback int32) int32 {
	if value.Valid {
		return value.Int32
	}
	return fallback
}
