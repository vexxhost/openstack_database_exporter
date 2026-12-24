package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadMetricsPrefix_Invalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exporter.yaml")
	_, err := loadMetricsPrefix(path, "")
	require.ErrorIs(t, err, os.ErrNotExist)

	for _, data := range []string{"metric_prefix: typo", "metrics_prefix: invalid-name"} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		_, err = loadMetricsPrefix(path, "")
		require.Error(t, err, data)
	}

	_, err = loadMetricsPrefix("", "9cloud")
	require.Error(t, err)
}

func TestLoadMetricsPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "exporter.yaml")
	require.NoError(t, os.WriteFile(path, []byte("metrics_prefix: cloud_db\n"), 0600))

	for _, tt := range []struct{ name, file, override, want string }{
		{"default", "", "", "openstack"},
		{"file", path, "", "cloud_db"},
		{"override", path, "custom", "custom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prefix, err := loadMetricsPrefix(tt.file, tt.override)
			require.NoError(t, err)
			require.Equal(t, tt.want, prefix)
		})
	}
}
