package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSnapshotNamePlan(t *testing.T) {
	ctx := context.Background()
	s := resourceSchema(NewSnapshotResource())
	prior := resourceValue(s, map[string]any{"instance": "vm", "id": "vm.snapshot1", "name": "snapshot1"})
	for _, tc := range []struct {
		name       string
		configName any
		planName   string
		replace    bool
	}{
		{"timeout change with automatic name", nil, "snapshot1", false},
		{"timeout change with explicit name", "snapshot1", "snapshot1", false},
		{"explicit rename", "backup", "backup", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]any{
				"instance": "vm", "name": tc.configName,
				"timeouts": map[string]tftypes.Value{
					"create": tftypes.NewValue(tftypes.String, "20m"),
					"delete": tftypes.NewValue(tftypes.String, nil),
				},
			}
			config := resourceValue(s, values)
			values["id"] = "vm.snapshot1"
			values["name"] = tc.planName
			proposed := resourceValue(s, values)
			server := providerserver.NewProtocol6(New("test")())()
			resp, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
				TypeName: "multipass_snapshot", PriorState: dynamicValue(t, prior),
				ProposedNewState: dynamicValue(t, proposed), Config: dynamicValue(t, config),
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range resp.Diagnostics {
				if d.Severity == tfprotov6.DiagnosticSeverityError {
					t.Fatalf("%s: %s", d.Summary, d.Detail)
				}
			}
			if (len(resp.RequiresReplace) > 0) != tc.replace {
				t.Fatalf("replacement paths %v, want replace=%v", resp.RequiresReplace, tc.replace)
			}
			planned, err := resp.PlannedState.Unmarshal(proposed.Type())
			if err != nil {
				t.Fatal(err)
			}
			if !tc.replace && !planned.Equal(proposed) {
				t.Fatalf("expected to retain snapshot identity on timeout change, got %s", planned)
			}
		})
	}
}
