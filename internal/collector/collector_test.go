package collector

import (
	"io"
	"log/slog"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestNewRegistry_AllEmpty(t *testing.T) {
	// When all URLs are empty, no collectors should be registered.
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := Config{}
	reg := NewRegistry(cfg, logger)

	// Gather should return no metric families (no collectors registered)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(mfs) != 0 {
		t.Fatalf("expected 0 metric families with empty config, got %d", len(mfs))
	}
}

func TestNewRegistry_MetricsPrefix(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tt := range []struct{ prefix, want string }{
		{"", "openstack_glance_up"},
		{"cloud_db", "cloud_db_glance_up"},
	} {
		t.Run(tt.want, func(t *testing.T) {
			// A malformed URL registers the down collector without opening a connection.
			reg := NewRegistry(Config{MetricsPrefix: tt.prefix, GlanceDatabaseURL: "%"}, logger)
			families, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			if len(families) != 1 || families[0].GetName() != tt.want {
				t.Fatalf("expected only %s, got %v", tt.want, families)
			}
		})
	}
}

func TestNewRegistry_ReturnsValidRegistry(t *testing.T) {
	// Verify the returned registry is a valid prometheus.Registry
	// (even with empty config, it should be usable)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := Config{}
	reg := NewRegistry(cfg, logger)

	if reg == nil {
		t.Fatal("expected non-nil registry")
	}

	// The exporter registry supports both gathering and registration.
	var _ prometheus.Gatherer = reg
	var _ prometheus.Registerer = reg
}
