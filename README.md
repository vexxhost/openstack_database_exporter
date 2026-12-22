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

## Manila quotas and logical share inventory

The Manila collector exports project quota gauges with `tenant`, `tenant_id`,
`domain_id` and `type` labels. The twelve families are:

- `openstack_sharev2_quota_shares`
- `openstack_sharev2_quota_bytes`
- `openstack_sharev2_quota_snapshots`
- `openstack_sharev2_quota_snapshot_bytes`
- `openstack_sharev2_quota_share_networks`
- `openstack_sharev2_quota_share_replicas`
- `openstack_sharev2_quota_replica_bytes`
- `openstack_sharev2_quota_share_groups`
- `openstack_sharev2_quota_share_group_snapshots`
- `openstack_sharev2_quota_backups`
- `openstack_sharev2_quota_backup_bytes`
- `openstack_sharev2_quota_per_share_bytes`

Six corresponding `openstack_sharev2_share_type_quota_` families use suffixes
`shares`, `bytes`, `snapshots`, `snapshot_bytes`, `share_replicas` and
`replica_bytes`. They add `share_type` (UUID) and `share_type_name` labels.
All quota families expose `type="limit"`, `type="in_use"` and `type="reserved"`,
except `quota_per_share_bytes`, which exposes only `limit`. There is no user
label. Only the limit value `-1` means unlimited; zero prohibits allocation.

Usage comes from Manila's persisted quota accounting, including signed usage
and reservations, rather than reconstructing usage from shares. Project totals
sum per-user rows with no share-type scope; share-type totals are kept separate
because they describe the same allocations. Reservations already in accounting
are not added again. These values describe provisioned quota consumption, not
physical backend consumption. The reads share a deadline but are not a single
transactional snapshot.

Each accounting component is summed independently. A NULL `in_use` or
`reserved` in any contributing row omits that component for the affected
project/resource or project/share-type/resource. The other component and
separately calculated totals remain available when valid. A numeric zero is
valid. A scope with no records for a resource still reports zero usage and
reservations.

Limits use configured defaults, then the persisted `default` quota class, then
project overrides, then share-type overrides. Share-type limits inherit project
limits where no type override exists. A stored NULL or limit below `-1` omits
the affected effective limit wherever it would take precedence. An applicable
explicit limit still takes precedence over an invalid inherited value. The
configured fallback applies when the stored default for the resource is absent.
Usage, reservations and other resource limits remain available independently.
User overrides discover project owners but never replace project limits.
Project-level coverage includes all eligible discovered projects, including
usage-only, override-only, idle and default-only projects. Configure Keystone
to discover idle projects and resolve project names and domains. Without
metadata, the owner ID becomes `tenant` and `domain_id` is empty.

Share-type quotas cover project/type pairs with a valid explicit limit or at
least one independently trustworthy recorded accounting component for a
supported resource after aggregation. Zero and unlimited limits qualify.
Recorded zero usage or reservations also qualify when that component is
complete. Defaults, NULL-only overrides, accounting with no trustworthy
components and zeros inferred from missing rows cannot establish a typed
scope. Within a qualifying pair, each limit and component follows the rules
above.
A missing type-specific sample can mean no qualifying records exist for that
pair or that a component was omitted as invalid. Treat usage as zero only
when the sample reports zero. A valid `share_type` ID still identifies its
type when the joined name is NULL or empty. Untyped usage belongs to project
accounting.

Use the existing `--quota.defaults-file` / `QUOTA_DEFAULTS_FILE` for effective
Manila `[quota]` settings. Source capacity settings remain in GiB:

```json
{
  "manila": {
    "shares": 50,
    "gigabytes": 1000,
    "snapshots": 50,
    "snapshot_gigabytes": 1000,
    "share_networks": 10,
    "share_replicas": 100,
    "replica_gigabytes": 1000,
    "share_groups": 50,
    "share_group_snapshots": 50,
    "backups": 10,
    "backup_gigabytes": 1000,
    "per_share_gigabytes": -1
  }
}
```

A supplied Manila section must contain all twelve integer values, each at least
`-1`; unknown fields, NULLs, fractions and overflow fail startup. No file, or a
file containing only another service section, uses the Manila 2025.2 defaults
above and logs a warning. Keep customized defaults synchronized with
`manila.conf`. Disabled Manila ignores its defaults and timeout validation.
`--manila.quota-query-timeout` / `MANILA_QUOTA_QUERY_TIMEOUT` sets the shared
deadline for the six quota reads (default `5s`, positive Go duration). Leave
room within the scrape timeout for inventory and project metadata collection.

`openstack_sharev2_quota_up` reports whether collection produced usable quota
data or a valid empty result. The unlabeled
`openstack_sharev2_quota_skipped_records` gauge counts invalid query result rows
per scrape. A row counts once when any of its exported fields is invalid,
including a missing required identity. One row can affect multiple samples.
Missing share-type names and resources outside the exported quota set have no
effect on the count.

| Collection outcome | `quota_up` | `quota_skipped_records` |
| --- | --- | --- |
| Complete collection with values | 1 | 0 |
| Valid empty result | 1 | 0 |
| Usable results with invalid data omitted | 1 | Positive |
| Queries succeed but invalid rows leave no usable quota samples | 0 | Positive |
| Query, connection or configuration failure | 0 | Absent |

Inventory health remains independent at `openstack_sharev2_up`. A quota
failure can leave inventory and other services available through HTTP 200.
An initial connection failure reports both health gauges as zero.

Quota utilization alerts can keep their health gate and continue evaluating
available samples during partial collection. Match usage and limit series by
their scope labels and require a positive finite limit. A missing usage or
limit sample leaves the corresponding result absent. For example, with
`job` and `instance` identifying the scrape target:

```promql
(
  openstack_sharev2_quota_shares{type="in_use"}
  / ignoring(type) (openstack_sharev2_quota_shares{type="limit"} > 0)
  > 0.9
) and on(job, instance) (openstack_sharev2_quota_up == 1)
```

Alert on omitted data with `openstack_sharev2_quota_skipped_records > 0` and
track quota availability separately with `openstack_sharev2_quota_up == 0`.
Use Prometheus target health for failed scrapes.

Inventory uses `ShareGetInventory` to emit one record per logical share,
including zero-instance shares and retained soft-deleted shares whose row is
still nondeleted. Instance status priority and active-replica preference select
one representative instance, with the replication-change/reverting exception
and instance ID tie-breaking. Status, type and availability zone come from that
same instance; missing instances leave that metadata empty. Status and count
metric names and label keys remain unchanged. The `size` label remains in GiB.

Historical inventory could report multiple instances of one logical share,
particularly during migrations. The current collector counts each logical
share once and uses representative instance metadata. This intentional
accounting correction applies to both capacity gauges and the existing
inventory counters, so historical capacity sums and share counts may decrease.

The deprecated inventory gauge `openstack_sharev2_share_gb` reports capacity
in GiB. Its preferred replacement, `openstack_sharev2_share_bytes`, reports
bytes using the same labels and logical shares. Both gauges are emitted
temporarily while dashboards and recording rules migrate. The intended
transition is one upstream release. Actual removal timing depends on
VEXXHOST's release strategy.

Update queries to use `openstack_sharev2_share_bytes` and adjust thresholds
and units accordingly. Byte-valued metrics multiply source GiB by `2^30`,
including negative usage, reservations and inventory values. The unlimited
quota **limit** of `-1` keeps its sentinel value.

This contribution uses the raw project/share-type quota queries and
`ShareGetInventory` from
[vexxhost/openstackdb#12](https://github.com/vexxhost/openstackdb/pull/12),
released in openstackdb v0.4.0 alongside the inherited Octavia queries.
The quota usage queries preserve NULL accounting fields and filter out rows
without a project ID before returning results. The skipped-record gauge covers
only returned rows. A row that fails decoding in the repository API causes a
query failure.

## Designate

Set `DESIGNATE_DATABASE_URL` to enable the five Designate metrics. Set
`DESIGNATE_DISABLE_RECORDSETS_STATUS=true` or pass
`--designate.disable-recordsets-status` to skip the per-recordset status metric
and its SQL query while retaining the other four metrics.
