package main

import (
	"cmp"
	"fmt"
	"os"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v2"

	"github.com/vexxhost/openstack_database_exporter/internal/collector"
)

func loadMetricsPrefix(path, override string) (string, error) {
	var cfg struct {
		MetricsPrefix string `yaml:"metrics_prefix"`
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if err := yaml.UnmarshalStrict(data, &cfg); err != nil {
			return "", fmt.Errorf("parse %s: %w", path, err)
		}
	}
	prefix := cmp.Or(override, cfg.MetricsPrefix, collector.Namespace)
	if !model.LegacyValidation.IsValidMetricName(prefix) {
		return "", fmt.Errorf("invalid metrics_prefix %q: expected a Prometheus metric name", prefix)
	}
	return prefix, nil
}
