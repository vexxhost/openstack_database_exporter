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

## Cinder quotas

Cinder quota collection uses SELECT-only `openstackdb` repository reads. Supply
Cinder and Keystone database URLs with read-only credentials for project names
and `domain_id` labels. Without Keystone metadata, `tenant` falls back to
the project ID and `domain_id` is empty. Project-level quotas cover all projects
discovered through recognized limits, usage or cached Keystone metadata. This
includes idle projects, projects using defaults and usage-only projects, even
when they have no current volumes.

Set `--cinder.quota-query-timeout` / `CINDER_QUOTA_QUERY_TIMEOUT` (default `5s`)
shorter than the scrape timeout. All quota SQL reads share this deadline.
`openstack_cinder_quota_up=1` indicates successful collection, not necessarily
complete coverage of every individual quota scope. Isolated malformed records
are logged and omitted as described below. Database query failures, timeouts,
and unrecoverable global errors fail closed: quota_up is 0 with no quota data.
The existing `openstack_cinder_up` inventory health gauge remains separate.
The existing resolver's Keystone refresh is separate from this SQL deadline.

On each successful scrape, the unlabeled `openstack_cinder_quota_skipped_records`
gauge counts each of the following source rows once, including rows with
multiple problems.

- Recognized project quota rows with a stored limit below -1.
- Project limit, usage and enabled default-class rows with a `volumes_`,
  `snapshots_` or `gigabytes_` prefix and a nonempty type name that cannot
  be matched to exactly one active type. The type may be missing or ambiguous.

The gauge excludes unrelated resources, type registry rows, and other errors
such as duplicates or malformed shared defaults alone. It is zero when neither
condition occurs and absent on fatal failure. Check logs for other omissions.

Add a complete `cinder` section to `--quota.defaults-file` / `QUOTA_DEFAULTS_FILE`:

```json
{
  "cinder": {
    "volumes": 10,
    "snapshots": 10,
    "backups": 10,
    "groups": 10,
    "gigabytes": 1000,
    "backup_gigabytes": 1000,
    "per_volume_gigabytes": -1,
    "use_default_quota_class": true
  }
}
```

These are upstream 2025.2 configuration defaults; mirror any customized Cinder
settings (`per_volume_gigabytes` corresponds to `per_volume_size_limit`). Existing
Octavia files remain valid: absent Cinder settings select upstream defaults
with a warning. `use_default_quota_class` is optional and defaults to true.
Project overrides take precedence over the active `default` quota-class entries,
then deployment defaults. Set the switch false to mirror Cinder's corresponding
option. Type resources default independently to -1, rather than inheriting the
aggregate project limit. Request-context custom quota classes and alternative
quota drivers cannot be inferred from the database; this collector models the
standard DbQuotaDriver with no custom request-context quota class.

The following quota families use the `openstack_cinder_` prefix and labels
`tenant,tenant_id,domain_id`. Type-specific families also use `volume_type`
with the full name, including underscores.

| Families | Measurements |
| --- | --- |
| `quota_volumes`, `quota_snapshots`, `quota_backups`, `quota_groups` | `type=limit,in_use,reserved` |
| `quota_per_volume_bytes` | `type=limit` only |
| `limits_volume_max_bytes`, `limits_volume_used_bytes`, `limits_volume_reserved_bytes` | Aggregate byte limit, in-use and reserved |
| `limits_backup_max_bytes`, `limits_backup_used_bytes`, `limits_backup_reserved_bytes` | Backup byte limit, in-use and reserved |
| `volume_type_quota_volumes`, `volume_type_quota_snapshots` | `type=limit,in_use,reserved` |
| `volume_type_quota_bytes` | Type byte limit |
| `volume_type_quota_in_use_bytes`, `volume_type_quota_reserved_bytes` | Type byte usage and reservations |

All five preferred type families cover only project/type pairs with a valid
explicit override or recorded accounting for a unique active type. Zero and
unlimited overrides and recorded zeros qualify. Shared defaults and NULL
overrides alone do not. A missing series may indicate inheritance without
project-specific records, an unavailable type or invalid data. Do not assume
zero. Only the deprecated `volume_type_quota_gigabytes` still covers every
project × active type, subject to the same validity checks.

For P projects, T unique active types and S qualifying pairs, the preferred
quota families emit up to `19P + 9S` series. Temporary GiB gauges add up to
`4P + P*T`, plus two separate health and diagnostic series per successful scrape.

Usage and reservations are the recorded enforcement accounting, not physical
backend consumption. Aggregate bytes normally include volumes **and**
snapshots; `no_snapshot_gb_quota` changes Cinder's accounting, which the exporter
reads as maintained. Type and aggregate measurements overlap: do not add them.
Reservations are not additionally summed from reservation records or expired by
the exporter. Independent SQL reads are not an atomic quota-check transaction.

Zero limits are preserved; -1 means unlimited. The project's NULL override falls
through to defaults, as in `DbQuotaDriver.get_project_quotas`; a NULL default-class
limit cannot supply a valid inherited limit. Invalid or duplicate default-class
records omit only dependent limits; explicit valid project overrides and recorded
accounting remain available. NULL or empty default resource names are ignored.
NULL/empty volume-type names and duplicate active names omit the affected types.
No ambiguous record is selected and no invalid limit is replaced by zero or a
configuration fallback. Duplicate project/resource limits or usage omit only the
affected scope; other valid metrics remain available. Negative `in_use` and
`reserved` counters remain signed and capacity values scale to bytes. A stored
project limit below -1 suppresses that limit in both units. Independent usage
and reservations remain available. Malformed project identities still fail collection.
Active rows use Cinder's Boolean `deleted=0`.

For alerts, use `(in_use + reserved) / limit` only for positive finite limits,
and gate on quota health; zero and unlimited limits need separate handling.
Aggregate project usage by domain once, choosing a single exporter source where
API and DB exporters expose identical capacity names. Summed project limits are
allocated project quotas, not a shared domain enforcement limit.

Semantics were checked against release-tagged Cinder 27.0.0 (2025.2):
[quota engines/defaults](https://github.com/openstack/cinder/blob/27.0.0/cinder/quota.py),
[accounting and synchronization](https://github.com/openstack/cinder/blob/27.0.0/cinder/db/sqlalchemy/api.py),
and [models](https://github.com/openstack/cinder/blob/27.0.0/cinder/db/sqlalchemy/models.py).
Model comments calling NULL unlimited conflict with the actual driver path;
the behavior above follows that path. Quota values are never repaired.


### Cinder capacity migration

The exporter temporarily emits each deprecated GiB gauge alongside its preferred
byte gauge. The intended transition lasts one upstream release, subject to
VEXXHOST's release strategy. Migrate dashboards, rules and thresholds to bytes
and avoid summing both representations. Multiply GiB by 1073741824 (2^30).
Only unlimited quota **limits** retain `-1`. Signed usage, reservations and
inventory values scale normally.

| Deprecated GiB gauge | Preferred byte gauge |
| --- | --- |
| `openstack_cinder_limits_volume_max_gb` | `openstack_cinder_limits_volume_max_bytes` |
| `openstack_cinder_limits_volume_used_gb` | `openstack_cinder_limits_volume_used_bytes` |
| `openstack_cinder_limits_backup_max_gb` | `openstack_cinder_limits_backup_max_bytes` |
| `openstack_cinder_limits_backup_used_gb` | `openstack_cinder_limits_backup_used_bytes` |
| `openstack_cinder_volume_type_quota_gigabytes` | `openstack_cinder_volume_type_quota_bytes` |
| `openstack_cinder_volume_gb` | `openstack_cinder_volume_bytes` |

The four legacy project gauges keep `tenant,tenant_id`. The legacy type gauge
adds only `volume_type`. Their byte replacements add `domain_id`, so adjust
joins and aggregations. The type byte limit also has the sparse coverage above.
Both inventory gauges keep `id,name,status,availability_zone,bootable,tenant_id,user_id,volume_type,server_id`.

Both units use the same corrected accounting. Historical fixed fallbacks of
1000 GiB for projects and -1 for types gave way to the precedence rules above.
NULL project limits now inherit instead of reading as zero. Invalid or
ambiguous data can leave gaps in both representations.

The new capacity families `openstack_cinder_limits_volume_reserved_bytes`,
`openstack_cinder_limits_backup_reserved_bytes`,
`openstack_cinder_quota_per_volume_bytes`,
`openstack_cinder_volume_type_quota_in_use_bytes` and
`openstack_cinder_volume_type_quota_reserved_bytes` are introduced directly in
bytes. Configuration and SQL resource keys still use `gigabytes`, and the
`openstack_cinder_volume_status` **size label stays in GiB**. Volume inventory
keeps its existing labels and attachment-row behavior.

## Designate

Set `DESIGNATE_DATABASE_URL` to enable the five Designate metrics. Set
`DESIGNATE_DISABLE_RECORDSETS_STATUS=true` or pass
`--designate.disable-recordsets-status` to skip the per-recordset status metric
and its SQL query while retaining the other four metrics.
