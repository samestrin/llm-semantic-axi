package mcpserver

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestBuildCallersArgs(t *testing.T) {
	tests := []struct {
		name string
		args map[string]interface{}
		want []string
	}{
		{
			name: "symbol only",
			args: map[string]interface{}{"symbol": "ResolveRefs"},
			want: []string{"callers", "--", "ResolveRefs"},
		},
		{
			name: "symbol with backend selection",
			args: map[string]interface{}{
				"symbol":     "ResolveRefs",
				"storage":    "qdrant",
				"collection": "code",
			},
			want: []string{"callers", "--storage", "qdrant", "--collection", "code", "--", "ResolveRefs"},
		},
		{
			// Epic 28.2 T5: resolved_only forwards --resolved-only, which hides
			// the by_name name matches.
			name: "resolved only",
			args: map[string]interface{}{"symbol": "ResolveRefs", "resolved_only": true},
			want: []string{"callers", "--resolved-only", "--", "ResolveRefs"},
		},
		{
			name: "resolved only false adds no flag",
			args: map[string]interface{}{"symbol": "ResolveRefs", "resolved_only": false},
			want: []string{"callers", "--", "ResolveRefs"},
		},
		{
			// Epic 63 T2: the CLI walks callers since Epic 30, but a depth or
			// limit an MCP client sent was dropped, so it got the depth-1
			// answer with no sign that its request was ignored.
			name: "depth and limit as JSON numbers",
			args: map[string]interface{}{"symbol": "ResolveRefs", "depth": float64(3), "limit": float64(25)},
			want: []string{"callers", "--depth", "3", "--limit", "25", "--", "ResolveRefs"},
		},
		{
			name: "depth without limit",
			args: map[string]interface{}{"symbol": "ResolveRefs", "depth": float64(5)},
			want: []string{"callers", "--depth", "5", "--", "ResolveRefs"},
		},
		{
			name: "every option together",
			args: map[string]interface{}{
				"symbol": "ResolveRefs", "storage": "qdrant", "collection": "code",
				"depth": float64(2), "limit": float64(1), "resolved_only": true,
			},
			want: []string{"callers", "--storage", "qdrant", "--collection", "code", "--depth", "2", "--limit", "1", "--resolved-only", "--", "ResolveRefs"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildCallersArgs(tt.args)
			if strings.Join(got, " ") != strings.Join(tt.want, " ") {
				t.Errorf("buildCallersArgs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateCallersArgs(t *testing.T) {
	tests := []struct {
		name      string
		args      map[string]interface{}
		wantError bool
	}{
		{name: "valid symbol", args: map[string]interface{}{"symbol": "ResolveRefs"}, wantError: false},
		{name: "missing symbol", args: map[string]interface{}{}, wantError: true},
		{name: "empty symbol", args: map[string]interface{}{"symbol": ""}, wantError: true},
		{name: "whitespace symbol", args: map[string]interface{}{"symbol": "   "}, wantError: true},
		{name: "wrong type", args: map[string]interface{}{"symbol": 42}, wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCallersArgs(tt.args)
			if (err != nil) != tt.wantError {
				t.Errorf("validateCallersArgs() error = %v, wantError %v", err, tt.wantError)
			}
		})
	}
}

// TestCallersAndImpactRejectTheSameWalkArguments defends the shared depth and
// limit rules: a value one tool refuses must not reach the CLI through the
// other, and both must say why in the same words after the command name.
func TestCallersAndImpactRejectTheSameWalkArguments(t *testing.T) {
	const (
		badDepth = "depth must be between 1 and 5"
		badLimit = "limit must be a positive integer"
	)
	for _, tc := range []struct {
		name string
		key  string
		val  interface{}
		want string // empty means accepted
	}{
		{"lowest depth", "depth", float64(1), ""},
		{"highest depth", "depth", float64(5), ""},
		{"zero depth", "depth", float64(0), badDepth},
		{"negative depth", "depth", float64(-1), badDepth},
		{"excess depth", "depth", float64(6), badDepth},
		{"lowest limit", "limit", float64(1), ""},
		{"zero limit", "limit", float64(0), badLimit},
		{"negative limit", "limit", float64(-1), badLimit},
	} {
		for _, cmd := range []string{"callers", "impact"} {
			t.Run(cmd+" "+tc.name, func(t *testing.T) {
				_, err := buildArgs(cmd, map[string]interface{}{"symbol": "Target", tc.key: tc.val})
				if tc.want == "" {
					if err != nil {
						t.Errorf("buildArgs rejected %s=%v: %v", tc.key, tc.val, err)
					}
					return
				}
				if want := cmd + " " + tc.want; err == nil || err.Error() != want {
					t.Errorf("buildArgs(%s=%v) error = %v, want %q", tc.key, tc.val, err, want)
				}
			})
		}
	}
}

func TestCallersCommandRegistered(t *testing.T) {
	found := false
	for _, cmd := range RegisteredCommands() {
		if cmd == "callers" {
			found = true
		}
	}
	if !found {
		t.Error("callers is not in the command registry, so the tool cannot be dispatched")
	}
}

func TestCallersToolDefinition(t *testing.T) {
	var tool *ToolDefinition
	for i, td := range GetToolDefinitions() {
		if td.Name == ToolPrefix+"callers" {
			tool = &GetToolDefinitions()[i]
			break
		}
	}
	if tool == nil {
		t.Fatalf("%scallers is not exposed as a tool", ToolPrefix)
	}

	if tool.Description == "" {
		t.Error("callers tool needs a description")
	}

	var schema struct {
		Type       string                            `json:"type"`
		Properties map[string]map[string]interface{} `json:"properties"`
		Required   []string                          `json:"required"`
	}
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatalf("callers schema is not valid JSON: %v", err)
	}

	if _, ok := schema.Properties["symbol"]; !ok {
		t.Errorf("callers schema is missing the symbol property: %v", schema.Properties)
	}

	// Epic 28.2 T5: an MCP client can only ask for the resolved answer alone
	// if the schema offers the parameter.
	if p, ok := schema.Properties["resolved_only"]; !ok || p["type"] != "boolean" {
		t.Errorf("callers schema does not list a boolean resolved_only: %v", schema.Properties)
	}

	// Epic 63 T2: the bounds are advertised so a client can keep to them
	// before the call, and they are the CLI's own.
	depth := schema.Properties["depth"]
	if depth["type"] != "integer" || depth["minimum"] != float64(1) || depth["maximum"] != float64(5) {
		t.Errorf("callers depth schema = %v, want an integer from 1 to 5", depth)
	}
	limit := schema.Properties["limit"]
	if limit["type"] != "integer" || limit["minimum"] != float64(1) {
		t.Errorf("callers limit schema = %v, want an integer of at least 1", limit)
	}
	if !reflect.DeepEqual(schema.Required, []string{"symbol"}) {
		t.Errorf("callers required = %v, want symbol only", schema.Required)
	}
}
