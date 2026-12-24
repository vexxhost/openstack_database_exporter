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

## Metric prefix

The default prefix is `openstack`. To change `openstack_glance_up` to
`cloud_db_glance_up`, for example, set `METRICS_PREFIX=cloud_db` or pass
`--metrics-prefix=cloud_db`. The exporter adds the separating underscore.

Alternatively, start the exporter with `--config.file=exporter.yaml`:

```yaml
metrics_prefix: cloud_db
```

The command-line flag takes precedence over the environment variable, then the
YAML file, then the default. The exporter YAML file currently accepts only
`metrics_prefix`; `--web.config.file` remains separate for HTTP security settings.
Restart the exporter after changing the prefix and update any dashboards and
alert rules that reference the old names.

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

## Designate

Set `DESIGNATE_DATABASE_URL` to enable the five Designate metrics. Set
`DESIGNATE_DISABLE_RECORDSETS_STATUS=true` or pass
`--designate.disable-recordsets-status` to skip the per-recordset status metric
and its SQL query while retaining the other four metrics.
