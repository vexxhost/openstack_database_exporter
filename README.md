# OpenStack Database Exporter

This is a Prometheus exporter that aims to pull some of the data that is
provided by the [OpenStack Exporter](https://github.com/openstack-exporter/openstack-exporter)
but directly from the database.

## Why?

The existance of this exporter is an OpenStack bug.  At scale, the APIs
become extremely sluggish at operating with large number of API requests.

In addition, certain queries can be done far more effectively directly
without going through many different API calls.  The goal of this exporter
is to be operator-facing and providing high performance for large scale
clouds.

## Database queries

Service database APIs, SQL definitions, and integration schema fixtures are
maintained in [openstackdb](https://github.com/vexxhost/openstackdb). This exporter
owns Prometheus collectors and metric-output tests. Query changes belong in
openstackdb; update the pinned module version here after validating compatibility.

```sh
go test -short -race ./...
# Requires Docker for MariaDB fixtures and exporter end-to-end tests.
go test -race -tags integration -timeout 15m ./...
go build ./cmd/openstack-database-exporter
```

Integration tests load embedded fixtures from the pinned openstackdb module.
Database URLs and exporter configuration remain the same.

## Octavia project quotas

The Octavia collector exports `openstack_loadbalancer_quota_{loadbalancer,listener,pool,member,healthmonitor,l7policy,l7rule}`
as gauges with `tenant`, `tenant_id`, `domain_id` and `type` labels. Each
resource exposes current limits (`type="limit"`) and sampled usage
(`type="in_use"`) when available. Octavia does not expose reserved measurements.
Usage counts objects in each resource table with a nonempty project ID,
excluding `provisioning_status='DELETED'`. ERROR and transitional states count.
These are project counts, not per-load-balancer counts or traffic statistics.

Object counts can differ from Octavia's cached `quotas.in_use_*` values, which
Octavia normally uses for quota enforcement. Drift can persist until corrected;
these metrics do not guarantee that Octavia will accept another creation.
Before enabling quota alerts, compare representative per-project counts with
the service API, the cached accounting values and effective service defaults
on a representative database snapshot. Investigate persistent differences rather
than assuming they will resolve. With `openstack_loadbalancer_quota_up == 1`,
limits-based rules can evaluate current limits even while usage is unavailable.
Evaluate utilization only where matching `type="in_use"` and `type="limit"`
series are present and the limit is positive. A limit of `-1` represents
unlimited and `0` prohibits allocation. Zero-limit violations need a separate
`in_use > 0` check. Treat missing usage as unavailable.

Configure `--octavia.database-url` / `OCTAVIA_DATABASE_URL` and, for project names,
domains and idle projects, `--keystone.database-url` / `KEYSTONE_DATABASE_URL`.
Without available project metadata, observed project IDs are retained as `tenant`
and `tenant_id`, and `domain_id` is empty. Idle projects cannot be discovered from
Octavia alone. The project cache retains last successful metadata on a refresh
failure; cached names/domains can therefore be stale. Orphaned projects in Octavia
remain visible.

Octavia configuration defaults are not stored in its database. The optional
`--quota.defaults-file` / `QUOTA_DEFAULTS_FILE` supplies all seven effective
`[quotas]` defaults. With no path, the exporter starts and logs a warning that
it assumes Octavia 2025.2 upstream unlimited (`-1`) defaults for every resource.
If service defaults are customized, generate this file from the same values
that render `octavia.conf` and update both together to avoid configuration drift.
The file uses JSON and may be shared with other services. Octavia reads its
own section and uses the built-in unlimited defaults if that section is absent.

```json
{
  "octavia": {
    "loadbalancer": -1,
    "listener": -1,
    "pool": -1,
    "member": -1,
    "healthmonitor": -1,
    "l7policy": -1,
    "l7rule": -1
  }
}
```

Map `loadbalancer` and `healthmonitor` to service settings
`default_load_balancer_quota` and `default_health_monitor_quota`; the other five
map to `default_<resource>_quota`. An explicit project value always wins over
the configured default; a NULL or missing override uses that default. Zero
and `-1` are preserved. An unreadable or malformed file fails startup when
Octavia is enabled. A supplied Octavia section must contain all seven defaults.
When Octavia is disabled, the file is ignored. Unknown Octavia resource names,
NULLs, fractions, overflow and values below `-1` are rejected.
Programmatic `collector.Config` callers may omit `OctaviaQuotaDefaults` (nil)
to use upstream defaults with a warning, or supply a complete map.

Each scrape reads quota limits and resolves current project labels. After a
successful limits read, a scrape can start one asynchronous resource recount.
The triggering scrape uses the previously completed result without waiting for
the new attempt. On startup, limits appear first. Usage appears
on a later scrape after the first successful recount. Each collector waits at
least 60 seconds after **completion** of any attempt before another scrape can
start a recount. The intended scrape interval is 60 seconds or less. At DEV1's
observed interval of about 30 seconds, successful refreshes normally occur
about every 90 seconds. Each exporter replica schedules its own recounts.
A database statement can continue running after client cancellation.

Usage is available while the latest completed recount succeeded and its age is
at most 180 seconds since completion. Slower or delayed scrapes can leave gaps
in usage. With sufficiently long intervals, every scrape can trigger a recount
despite the cooldown and every completed snapshot can expire before the next
scrape uses it. Availability depends on query completion timing, scrape jitter
and failures. A failed refresh suppresses usage until recovery. Projects
known at admission or present in the result receive zero for resources absent
from a complete count. Newly discovered projects receive limits until sampled.
A disappeared project with previously counted resources can remain visible
until refresh or expiry.

The following gauges have no exporter-added labels.

| Gauge | Meaning |
| --- | --- |
| `openstack_loadbalancer_quota_up` | 1 when quota limits collection succeeded, including a successful empty result, and 0 on a fatal quota collection error. Usage availability is independent of this gauge. |
| `openstack_loadbalancer_quota_usage_recount_up` | Outcome of the latest completed recount (1 for success, 0 for failure). Absent until the first completion. |
| `openstack_loadbalancer_quota_usage_recount_last_success_timestamp_seconds` | Unix time of the last successful completion. Absent until first success and retained across failures and expiry until restart. |

To detect a failed attempt, use `openstack_loadbalancer_quota_usage_recount_up == 0`.
Even when the latest completed attempt succeeded, usage can expire or lack
coverage for newly discovered projects. For the age of the last successful
recount in seconds, use
`time() - openstack_loadbalancer_quota_usage_recount_last_success_timestamp_seconds`.

Failed limits collection omits quota resource samples and retains known recount
diagnostics. Prometheus target `up` describes the scrape, and
`openstack_loadbalancer_up` describes inventory health. A successful HTTP
response can carry partial quota data. Initial Octavia connection failure
reports quota health as 0. Disabling Octavia omits these gauges.

Both database reads have their own timeout, configured with
`--octavia.quota-query-timeout` / `OCTAVIA_QUOTA_QUERY_TIMEOUT` (default
`5s`). Allow room in the scrape budget for the limits query, shared database
pool contention, Keystone metadata refresh, other collectors and response delivery.

Measure query plans and latency on a representative snapshot before rollout.

These metrics use the Octavia quota queries from
[vexxhost/openstackdb#11](https://github.com/vexxhost/openstackdb/pull/11),
released in openstackdb v0.4.0, which this module requires.

## Designate

Set `DESIGNATE_DATABASE_URL` to enable the five Designate metrics. Set
`DESIGNATE_DISABLE_RECORDSETS_STATUS=true` or pass
`--designate.disable-recordsets-status` to skip the per-recordset status metric
and its SQL query while retaining the other four metrics.
