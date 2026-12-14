package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfig_Routing_PlacementDefaultsOff(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(twoModels))
	require.NoError(t, err)
	assert.False(t, cfg.Routing.Placement)
}

func TestConfig_Routing_PlacementOn(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(twoModels + "\nrouting:\n  placement: true\n"))
	require.NoError(t, err)
	assert.True(t, cfg.Routing.Placement)
}

// Placement reads GPU memory from the performance monitor; with the monitor
// off every start would fail closed, so the config is refused at load.
func TestConfig_Routing_PlacementNeedsPerformanceMonitor(t *testing.T) {
	yaml := twoModels + "\nperformance:\n  disabled: true\nrouting:\n  placement: true\n"
	_, err := LoadConfigFromReader(strings.NewReader(yaml))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "routing.placement")
}
