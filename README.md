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

### Neutron project quotas

The nine existing resource gauges keep their names. Their prefix is
`openstack_neutron_quota_`, followed by `floatingip`, `router`, `network`,
`port`, `security_group`, `security_group_rule`, `subnet`, `subnetpool`, or
`rbac_policy`.

| Metric families | Previous labels | Current labels |
| --- | --- | --- |
| Nine resource quota gauges | `tenant`, `type` | `tenant`, `tenant_id`, `domain_id`, `type` |
| `openstack_neutron_quota_up`, `openstack_neutron_quota_skipped_records` | Absent | None |

All nine resource gauges keep the three `type` values `limit`, `used`, and
`reserved`. The `reserved` value now measures active reservations in place of
the historical constant zero. Use `type="used"` for Neutron quota usage.
Other collectors, such as Octavia, use `type="in_use"` for quota usage. Use the
service-specific selector in cross-service dashboards and recording rules.

Previously, Neutron emitted quota metrics for projects found in quota override
rows or Keystone. The `tenant` label used the Keystone name when the project
was known and the ID when it was unknown. The collector now also discovers
projects from usage and reservation rows. `tenant_id` holds the project ID.
`tenant` uses the Keystone project name when available, and `domain_id` holds
the Keystone domain ID. A failed metadata refresh retains cached metadata. If
there is no Keystone entry for a project, `tenant` falls back to the project ID
and `domain_id` is empty. An empty Keystone name also falls back to the project
ID and retains the resolved domain ID.

The added labels create new time series at rollout, so historical samples still
have the old label set. A selector such as
`openstack_neutron_quota_port{type="used"}` still matches the resource gauge.
Update dashboard groupings, recording rules, alerts, and vector matches that
depend on the old label set. Use `tenant_id` for project grouping and joins
when both inputs expose that label, with any additional labels needed for a
unique match. Use `domain_id` for domain grouping. Project names can repeat
across domains. Metadata changes, including recovery from fallback, can create
another series for the same project ID.

This implementation assumes **Neutron 2025.2 DbQuotaNoLockDriver**. Usage counts
rows owned directly by each project; reservations sum active joined
`reservations`/`resourcedeltas` rows with `expiration >=` one UTC database-clock cutoff per scrape.
Expired and NULL-expiration reservations are excluded. Multiple expiration
groups contribute to the same total, matching corrected 27.0.4 aggregation.
It does not use `quotausages` or support legacy/null/custom driver accounting.
Separate SQL reads can race with mutations.

Extend the shared `--quota.defaults-file` JSON with:

```json
{"neutron":{"floatingip":50,"router":10,"network":100,"port":500,"security_group":10,"security_group_rule":100}}
```

A supplied `neutron` section requires these six integer values and optionally
accepts `subnet`, `subnetpool`, and `rbac_policy`. When omitted, these optional
defaults are `100`, `-1` (the upstream global `default_quota`), and `10`,
respectively. Existing six-key files remain valid. NULLs, missing required keys,
duplicate keys, trailing content, unknown resources and non-integers are
invalid. Zero is valid; negative configured defaults normalize to unlimited `-1`
as in Neutron. If no section/file is supplied, the collector logs its upstream
2025.2 default assumption (values shown above). Project overrides take
precedence, including zero and recorded negative limits. These defaults are
independent of other services. SQL alone cannot discover deployment
configuration.

`--neutron.quota-query-timeout` (`NEUTRON_QUOTA_QUERY_TIMEOUT`, default `5s`)
provides a positive shared deadline for quota SQL reads. Optional metadata
refresh is bounded by the remaining time in that deadline. Set it below the
scrape timeout. `openstack_neutron_quota_up` is 1 only after required SQL reads
succeed; query, timeout or global configuration failures emit only quota health
0. Isolated malformed records omit affected scopes with health 1. It remains
registered after a connection failure, separately from inventory
`openstack_neutron_up`. Missing metadata uses cached data or project-ID
fallback; refresh failures are logged without database error text. Metadata
freshness is not certified by quota health. A metadata refresh that exhausts the
remaining deadline does not discard valid quota samples or set quota health to
0. Invalid defaults or timeout settings are logged once at startup with
structured source, known key and reason fields; raw configuration, file paths,
unknown key text and driver errors are not logged. Invalid Neutron-section
defaults or timeout settings leave unrelated metrics operational. Shared-file
parsing failures may still prevent startup when another service rejects the
file.

Supported-resource NULL overrides, duplicate project/resource quota or usage records, duplicate reservation
deltas, invalid reservation amounts and negative usage/reservation values omit all three
measurements for the affected `(project_id, resource)`. Neutron applies stored
NULL overrides directly; they do not imply inheritance. Zero and negative
(unlimited) limits remain valid. Missing owners conservatively omit the affected
resource across projects; missing resources omit that owner's resources. If
neither identifier is usable, all quota scopes are omitted. Later records cannot
restore invalidated scopes. Unknown extension resources are ignored for accounting
but their owners are discovered. Successful empty SQL results establish legitimate
zero usage/reservations. All nine resources, including `subnet`, `subnetpool` and
`rbac_policy`, report actual active reservations (27 series per healthy project).

`openstack_neutron_quota_skipped_records` is an unlabeled gauge emitted on
successful SQL collection, including zero on clean scrapes. It counts returned
records that fail validation, including each extra duplicate row; an invalid
usage aggregate counts once; each malformed raw reservation delta counts once. The first
otherwise valid row in an ambiguous group is not counted again. It does not count
omitted metric samples, SQL-filtered records, metadata failures or unsupported
extensions. It is absent when collection fails globally. Warnings use controlled
reasons, allowlisted resource names and hashed owner identifiers, with at most one
warning per reason per scrape.

Neutron stores naive UTC expiration timestamps. The reservation query uses
`UTC_TIMESTAMP()` once per statement, independently of the exporter clock and
connection location.

For quota usage and reservations across all nine resources, openstackdb v0.4.0
SQL filters out NULL owners. The collector skips returned usage aggregates and
active reservation deltas whose owner is exactly the empty string, without
counting them in `openstack_neutron_quota_skipped_records`. This covers system
resources stored with an empty owner. The filter checks only the owner field.
A row without a project ID cannot be charged to a project's quota. Whitespace-only
owners returned by SQL follow malformed-record handling, as do empty owners
on supported quota override rows. A usable project ID whose Keystone metadata
is missing still participates in quota accounting with the fallback labels above.

Usage totals exclude empty-owner rows. Historical totals that included an
empty-owner bucket can therefore be higher without a change in project-owned
usage. The old collector could emit `tenant=""` when a quota override introduced
the empty project ID. An empty-owner usage row alone did not create that series.

Before rollout, confirm the deployed driver, effective defaults, enabled resource
plugins, reservation schema, Keystone access, query plans and API patch version.
Do not sum unlimited limits as finite capacity. Use one authoritative quota
exporter target to avoid double counting overlapping API/database metrics.

## Designate

Set `DESIGNATE_DATABASE_URL` to enable the five Designate metrics. Set
`DESIGNATE_DISABLE_RECORDSETS_STATUS=true` or pass
`--designate.disable-recordsets-status` to skip the per-recordset status metric
and its SQL query while retaining the other four metrics.
