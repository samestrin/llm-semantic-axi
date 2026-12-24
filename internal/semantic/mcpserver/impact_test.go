package mcpserver

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestImpactToolIsRoutableWithValidatedArguments defends the MCP-to-CLI path,
// including transitive walk limits and the opt-in history flag.
func TestImpactToolIsRoutableWithValidatedArguments(t *testing.T) {
	registered, ok := commandRegistry["impact"]
	if !ok {
		t.Fatal("impact is absent from commandRegistry")
	}
	args := map[string]interface{}{
		"symbol": "ResolveRefs", "depth": float64(3), "limit": float64(25),
		"history": true, "storage": "qdrant", "collection": "code",
	}
	got, err := buildArgs("impact", args)
	want := []string{"impact", "--storage", "qdrant", "--collection", "code", "--depth", "3", "--limit", "25", "--history", "--", "ResolveRefs"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("buildArgs(impact) = %v, %v; want %v", got, err, want)
	}
	if registered.positional != "symbol" || registered.build == nil || registered.validate == nil {
		t.Errorf("impact registry entry = %+v, want builder, validator and symbol positional", registered)
	}
	for _, tc := range []struct {
		name string
		args map[string]interface{}
	}{
		{"missing symbol", map[string]interface{}{"depth": float64(1)}},
		{"blank symbol", map[string]interface{}{"symbol": "  "}},
		{"zero depth", map[string]interface{}{"symbol": "Target", "depth": float64(0)}},
		{"excess depth", map[string]interface{}{"symbol": "Target", "depth": float64(6)}},
		{"zero limit", map[string]interface{}{"symbol": "Target", "limit": float64(0)}},
		{"negative limit", map[string]interface{}{"symbol": "Target", "limit": float64(-1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateImpactArgs(tc.args); err == nil {
				t.Errorf("validateImpactArgs(%v) succeeded, want rejection", tc.args)
			}
		})
	}
	if got := buildImpactArgs(map[string]interface{}{"symbol": "Target"}); strings.Join(got, " ") != "impact -- Target" {
		t.Errorf("default impact args = %v", got)
	}
}

// TestImpactToolSchema defends the advertised tool contract: symbol is required,
// walk/history and backend settings are optional, and unsupported output modes
// are not exposed.
func TestImpactToolSchema(t *testing.T) {
	var tool *ToolDefinition
	defs := GetToolDefinitions()
	for i := range defs {
		if defs[i].Name == ToolPrefix+"impact" {
			tool = &defs[i]
			break
		}
	}
	if tool == nil {
		t.Fatal("llm_semantic_impact is not exposed")
	}
	var schema struct {
		Properties map[string]map[string]interface{} `json:"properties"`
		Required   []string                          `json:"required"`
	}
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatalf("impact schema: %v", err)
	}
	for _, name := range []string{"symbol", "depth", "limit", "history", "storage", "collection", "profile", "config"} {
		if _, ok := schema.Properties[name]; !ok {
			t.Errorf("impact schema lacks %s: %v", name, schema.Properties)
		}
	}
	for _, name := range []string{"json", "min", "full"} {
		if _, ok := schema.Properties[name]; ok {
			t.Errorf("impact schema unexpectedly exposes %s", name)
		}
	}
	if !reflect.DeepEqual(schema.Required, []string{"symbol"}) {
		t.Errorf("impact required = %v, want symbol only", schema.Required)
	}
	if got := schema.Properties["depth"]["minimum"]; got != float64(1) {
		t.Errorf("impact depth minimum = %v, want 1", got)
	}
	if got := schema.Properties["depth"]["maximum"]; got != float64(5) {
		t.Errorf("impact depth maximum = %v, want 5", got)
	}
}
