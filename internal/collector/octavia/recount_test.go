package octavia

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"github.com/vexxhost/openstack_database_exporter/internal/collector/project"
	octaviadb "github.com/vexxhost/openstackdb/octavia/db/repositories"
)

type controlledQuotaReader struct {
	projects  []string
	limitErr  error
	attempts  atomic.Int32
	responses chan []octaviadb.QuotaUsageGetAllRow
}

func (r *controlledQuotaReader) GetAll(context.Context) ([]octaviadb.Quota, error) {
	var rows []octaviadb.Quota
	for _, id := range r.projects {
		rows = append(rows, octaviadb.Quota{ProjectID: id})
	}
	return rows, r.limitErr
}
func (r *controlledQuotaReader) GetUsage(ctx context.Context) ([]octaviadb.QuotaUsageGetAllRow, error) {
	r.attempts.Add(1)
	select {
	case rows := <-r.responses:
		return rows, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func recountCollector(r quotaReader) *QuotasCollector {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := NewQuotasCollector(nil, logger, project.NewResolver(logger, nil, 0), testDefaults(), 5*time.Minute)
	c.quotas = r
	return c
}

func recountRegistry(r quotaReader) *prometheus.Registry {
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(recountCollector(r))
	return registry
}

// Include only member samples and the three unlabeled health/freshness gauges.
func gatherRecount(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	values := map[string]float64{}
	for _, f := range families {
		key := f.GetName()[len("openstack_loadbalancer_quota_"):]
		switch key {
		case "up", "usage_recount_up", "usage_recount_last_success_timestamp_seconds":
			require.Len(t, f.Metric, 1)
			require.Empty(t, f.Metric[0].GetLabel())
			require.NotNil(t, f.Metric[0].GetGauge())
			values[key] = f.Metric[0].GetGauge().GetValue()
			continue
		case "member":
		default:
			require.Contains(t, octaviaQuotaDescs, key)
			continue
		}
		for _, m := range f.Metric {
			labels := map[string]string{}
			for _, l := range m.Label {
				labels[l.GetName()] = l.GetValue()
			}
			require.Equal(t, map[string]string{"tenant": labels["tenant_id"], "tenant_id": labels["tenant_id"], "type": labels["type"], "domain_id": ""}, labels)
			require.NotEmpty(t, labels["tenant_id"])
			require.Contains(t, []string{"limit", "in_use"}, labels["type"])
			sample := labels["tenant_id"] + "/" + labels["type"]
			require.NotContains(t, values, sample)
			require.NotNil(t, m.GetGauge())
			values[sample] = m.GetGauge().GetValue()
		}
	}
	return values
}

func TestRecountLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &controlledQuotaReader{projects: []string{"idle", "removed"}, responses: make(chan []octaviadb.QuotaUsageGetAllRow)}
		reg := recountRegistry(r)
		gather := func() map[string]float64 { return gatherRecount(t, reg) }
		const outcome = "usage_recount_up"
		const timestamp = "usage_recount_last_success_timestamp_seconds"
		cold := gather()
		require.Equal(t, map[string]float64{"up": 1, "idle/limit": 40, "removed/limit": 40}, cold)
		time.Sleep(61 * time.Second)
		require.Equal(t, cold, gather())
		require.EqualValues(t, 1, r.attempts.Load())
		row := octaviadb.QuotaUsageGetAllRow{ProjectID: sql.NullString{String: "counted", Valid: true}, Resource: "member", InUse: 1 << 32}
		r.responses <- []octaviadb.QuotaUsageGetAllRow{row, row}
		synctest.Wait()
		first := float64(time.Now().Unix())
		r.projects = []string{"idle", "new"}
		partial := map[string]float64{"up": 1, outcome: 1, timestamp: first, "idle/limit": 40, "idle/in_use": 0, "new/limit": 40, "counted/limit": 40, "counted/in_use": 2 << 32}
		time.Sleep(time.Minute - time.Nanosecond)
		require.Equal(t, partial, gather())
		synctest.Wait()
		require.EqualValues(t, 1, r.attempts.Load())
		time.Sleep(time.Nanosecond)
		require.Equal(t, partial, gather())
		synctest.Wait()
		require.EqualValues(t, 2, r.attempts.Load())
		time.Sleep(2 * time.Minute)
		require.Equal(t, partial, gather()) // 180 seconds is still usable.
		time.Sleep(time.Nanosecond)
		expired := map[string]float64{"up": 1, outcome: 1, timestamp: first, "idle/limit": 40, "new/limit": 40}
		require.Equal(t, expired, gather())
		r.responses <- nil
		synctest.Wait()
		refreshed := map[string]float64{
			"up": 1, outcome: 1, timestamp: float64(time.Now().UnixNano()) / 1e9,
			"idle/limit": 40, "idle/in_use": 0, "new/limit": 40, "new/in_use": 0,
		}
		require.Equal(t, refreshed, gather())
		time.Sleep(time.Minute)
		r.limitErr = errors.New("limits unavailable")
		require.Equal(t, map[string]float64{"up": 0, outcome: 1, timestamp: refreshed[timestamp]}, gather())
		synctest.Wait()
		require.EqualValues(t, 2, r.attempts.Load())
		r.limitErr = nil
		require.Equal(t, refreshed, gather())
		row.InUse = -1
		r.responses <- []octaviadb.QuotaUsageGetAllRow{row}
		synctest.Wait()
		failed := map[string]float64{"up": 1, outcome: 0, timestamp: refreshed[timestamp], "idle/limit": 40, "new/limit": 40}
		time.Sleep(time.Minute - time.Nanosecond)
		require.Equal(t, failed, gather())
		synctest.Wait()
		require.EqualValues(t, 3, r.attempts.Load())
		time.Sleep(time.Nanosecond)
		require.Equal(t, failed, gather())
		r.responses <- nil
		synctest.Wait()
		refreshed[timestamp] = float64(time.Now().UnixNano()) / 1e9
		require.Equal(t, refreshed, gather())
		time.Sleep(time.Hour)
		synctest.Wait()
		require.EqualValues(t, 4, r.attempts.Load(), "no queued or periodic work")
	})
}

const cadenceRecountLatency = 20 * time.Millisecond

type cadenceQuotaReader struct {
	scrape   int
	attempts atomic.Int32
}

func (r *cadenceQuotaReader) GetAll(context.Context) ([]octaviadb.Quota, error) {
	// Repeat the review's jitter sequence. At a 60-second cadence, the
	// third scrape sees a snapshot aged 120 seconds and 5 milliseconds.
	latencies := [...]time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 30 * time.Millisecond}
	time.Sleep(latencies[r.scrape%len(latencies)])
	r.scrape++
	return []octaviadb.Quota{{ProjectID: "p"}}, nil
}

func (r *cadenceQuotaReader) GetUsage(context.Context) ([]octaviadb.QuotaUsageGetAllRow, error) {
	r.attempts.Add(1)
	time.Sleep(cadenceRecountLatency)
	return []octaviadb.QuotaUsageGetAllRow{
		{ProjectID: sql.NullString{String: "p", Valid: true}, Resource: "member", InUse: 3},
	}, nil
}

func TestRecountScrapeCadence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		usable   bool
	}{
		{"30s", 30 * time.Second, true},
		{"60s", time.Minute, true},
		{"5m", 5 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &cadenceQuotaReader{}
				reg := recountRegistry(r)
				start := time.Now()
				for scrape := range 41 {
					time.Sleep(time.Until(start.Add(time.Duration(scrape) * tc.interval)))
					metrics := gatherRecount(t, reg)
					scrapedAt := time.Since(start)
					time.Sleep(cadenceRecountLatency)
					synctest.Wait()
					require.EqualValues(t, 40, metrics["p/limit"], "scrape %d", scrape+1)
					require.EqualValues(t, 1, metrics["up"])
					if scrape > 0 && tc.usable {
						require.Contains(t, metrics, "p/in_use", "scrape %d (%s after start)", scrape+1, scrapedAt)
						require.EqualValues(t, 3, metrics["p/in_use"])
					} else {
						require.NotContains(t, metrics, "p/in_use")
					}
					if scrape > 0 {
						require.EqualValues(t, 1, metrics["usage_recount_up"])
					}
					if !tc.usable {
						require.EqualValues(t, scrape+1, r.attempts.Load(), "one recount per slow scrape")
					}
				}
			})
		})
	}
}

func TestConcurrentRecountAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &controlledQuotaReader{projects: []string{"p"}, responses: make(chan []octaviadb.QuotaUsageGetAllRow)}
		reg := recountRegistry(r)
		const n = 12
		start := make(chan struct{})
		done := make(chan map[string]float64, n)
		for range n {
			go func() { <-start; done <- gatherRecount(t, reg) }()
		}
		close(start)
		synctest.Wait()
		require.Len(t, done, n, "gathers must finish while usage query is blocked")
		for range n {
			require.Equal(t, map[string]float64{"up": 1, "p/limit": 40}, <-done)
		}
		require.EqualValues(t, 1, r.attempts.Load())
		r.responses <- nil
		synctest.Wait()
		require.Equal(t, map[string]float64{
			"up": 1, "p/limit": 40, "p/in_use": 0, "usage_recount_up": 1,
			"usage_recount_last_success_timestamp_seconds": float64(time.Now().UnixNano()) / 1e9,
		}, gatherRecount(t, reg))
		other := recountRegistry(r)
		require.Equal(t, map[string]float64{"up": 1, "p/limit": 40}, gatherRecount(t, other))
		synctest.Wait()
		require.EqualValues(t, 2, r.attempts.Load())
		r.responses <- nil
	})
}

func TestRecountCountOverflow(t *testing.T) {
	row := octaviadb.QuotaUsageGetAllRow{ProjectID: sql.NullString{String: "p", Valid: true}, Resource: "member", InUse: math.MaxInt64}
	counts, err := aggregateUsage(t.Context(), []octaviadb.QuotaUsageGetAllRow{row, row})
	require.Error(t, err)
	require.Nil(t, counts)
}

// Hold a scrape at its metric channel while the admitted refresh completes.
func TestRecountSnapshotDuringPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &controlledQuotaReader{projects: []string{"p"}, responses: make(chan []octaviadb.QuotaUsageGetAllRow)}
		c := recountCollector(r)
		reg := prometheus.NewRegistry()
		reg.MustRegister(c)
		_ = gatherRecount(t, reg)
		row := octaviadb.QuotaUsageGetAllRow{ProjectID: sql.NullString{String: "p", Valid: true}, Resource: "member", InUse: 4}
		r.responses <- []octaviadb.QuotaUsageGetAllRow{row}
		synctest.Wait()
		first := float64(time.Now().Unix())
		time.Sleep(time.Minute)
		ch := make(chan prometheus.Metric)
		go func() { c.Collect(ch); close(ch) }()
		synctest.Wait()
		row.InUse = 9
		r.responses <- []octaviadb.QuotaUsageGetAllRow{row}
		synctest.Wait()
		require.EqualValues(t, 9, gatherRecount(t, reg)["p/in_use"])
		var samples int
		for metric := range ch {
			var m dto.Metric
			require.NoError(t, metric.Write(&m))
			switch metric.Desc() {
			case recountTimestampDesc:
				require.Equal(t, first, m.GetGauge().GetValue())
				samples++
			case octaviaQuotaDescs["member"]:
				for _, l := range m.Label {
					if l.GetName() == "type" && l.GetValue() == "in_use" {
						require.EqualValues(t, 4, m.GetGauge().GetValue())
						samples++
					}
				}
			}
		}
		require.Equal(t, 2, samples)
	})
}
