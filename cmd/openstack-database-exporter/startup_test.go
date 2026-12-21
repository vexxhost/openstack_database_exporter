package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/require"
	"github.com/vexxhost/openstack_database_exporter/internal/collector"
)

func TestOctaviaQuotaStartup(t *testing.T) {
	valid := `{"octavia":{"loadbalancer":0,"listener":1,"pool":2,"member":-1,"healthmonitor":3,"l7policy":4,"l7rule":5},"nova":{"unrelated":"value"}}`
	for _, tc := range []struct {
		name, content, wantError string
	}{
		{name: "absent path"},
		{name: "missing file", wantError: "no such file"},
		{name: "malformed", content: "{", wantError: "parsing quota defaults"},
		{name: "empty section", content: `{"octavia":{}}`, wantError: "is required"},
		{name: "null section", content: `{"octavia":null}`, wantError: "is required"},
		{name: "incomplete", content: `{"octavia":{"member":1}}`, wantError: "is required"},
		{name: "unknown resource", content: strings.Replace(valid, `"member":-1`, `"member":-1,"members":0`, 1), wantError: "unknown octavia quota resource"},
		{name: "invalid value", content: strings.Replace(valid, `"member":-1`, `"member":-2`, 1), wantError: "must be -1 or non-negative"},
		{name: "unrelated only", content: `{"cinder":{},"manila":{},"neutron":{}}`},
		{name: "valid", content: valid},
	} {
		for _, enabled := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: " disabled", true: " enabled"}[enabled], func(t *testing.T) {
				path := ""
				if tc.name != "absent path" {
					path = filepath.Join(t.TempDir(), "defaults.json")
					if tc.name != "missing file" {
						require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
					}
				}
				url := ""
				if enabled {
					url = "unsupported://octavia/test"
				}
				defaults, err := loadOctaviaQuotaConfig(url, path, 5*time.Second)
				if enabled && tc.wantError != "" {
					require.ErrorContains(t, err, "octavia quota defaults file")
					require.ErrorContains(t, err, tc.wantError)
					return
				}
				require.NoError(t, err)
				if enabled {
					require.NoError(t, defaults.Validate())
					if tc.name != "valid" {
						for _, value := range defaults {
							require.EqualValues(t, -1, value)
						}
					} else {
						require.EqualValues(t, 0, defaults["loadbalancer"])
						require.EqualValues(t, 5, defaults["l7rule"])
						require.EqualValues(t, -1, defaults["member"])
					}
				} else {
					require.Nil(t, defaults)
				}
				// Unsupported synthetic URLs cannot connect to any database. The Nova
				// down gauge proves its collector was registered despite irrelevant files.
				reg := collector.NewRegistry(collector.Config{NovaDatabaseURL: "unsupported://nova/test", NovaAPIDatabaseURL: "unsupported://nova-api/test", OctaviaDatabaseURL: url, OctaviaQuotaDefaults: defaults}, slog.New(slog.NewTextHandler(io.Discard, nil)))
				response := httptest.NewRecorder()
				promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
				require.Equal(t, http.StatusOK, response.Code)
				require.Contains(t, response.Body.String(), "openstack_nova_up 0\n")
				if enabled {
					require.Contains(t, response.Body.String(), "openstack_loadbalancer_quota_up 0\n")
				} else {
					require.NotContains(t, response.Body.String(), "openstack_loadbalancer_quota_up")
				}
			})
		}
	}
}

func TestOctaviaQuotaStartupTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		_, err := loadOctaviaQuotaConfig("unsupported://octavia/test", "", timeout)
		require.ErrorContains(t, err, "timeout must be positive")
		_, err = loadOctaviaQuotaConfig("", "irrelevant", timeout)
		require.NoError(t, err)
	}
}
