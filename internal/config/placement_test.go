package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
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

func TestConfig_Routing_PlacementNeedsReadinessCheck(t *testing.T) {
	yaml := strings.Replace(twoModels, "cmd: echo gemma", "cmd: echo gemma\n    checkEndpoint: none", 1)
	yaml += "\nrouting:\n  placement: true\n"
	_, err := LoadConfigFromReader(strings.NewReader(yaml))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gemma")
	assert.Contains(t, err.Error(), "routing.placement")
	assert.Contains(t, err.Error(), "checkEndpoint")
}

func TestConfig_Routing_SchemaRejectsInvalidPlacement(t *testing.T) {
	data, err := os.ReadFile("../../config-schema.json")
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(data, &schema))
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
	require.NoError(t, err)
	base := map[string]any{"models": map[string]any{"m": map[string]any{"cmd": "serve"}}, "routing": map[string]any{"placement": true}}
	require.NoError(t, resolved.Validate(base))
	base["performance"] = map[string]any{"disabled": true}
	assert.Error(t, resolved.Validate(base), "placement needs performance monitoring")
	delete(base, "performance")
	base["models"] = map[string]any{"m": map[string]any{"cmd": "serve", "checkEndpoint": "none"}}
	assert.Error(t, resolved.Validate(base), "placement needs a readiness check")
	base["routing"] = map[string]any{"placement": false}
	assert.NoError(t, resolved.Validate(base), "checkEndpoint none remains valid without placement")
}
