package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

var zoneNamePattern = regexp.MustCompile(`^[^\s\p{Z}\x00\x0b\x85]+$`)
var zoneNonDigit = regexp.MustCompile(`[^0-9]`)

const zoneNameHint = "Use an availability-zone name such as zone2. Multipass interprets purely numeric values as list positions."

func (r *instanceResource) validateZonePlan(ctx context.Context, zone types.String, creating, unchanged bool) diag.Diagnostics {
	var diags diag.Diagnostics
	if err := multipasscli.RequireZones(r.versions); err != nil {
		diags.AddAttributeError(path.Root("zone"), "Availability zones unsupported", err.Error())
		return diags
	}
	// A no-op plan must remain possible during an outage. When replacing an
	// existing VM, waiting until launch to validate placement risks data loss.
	if unchanged {
		return diags
	}
	if zone.IsUnknown() {
		if !creating {
			diags.AddAttributeError(path.Root("zone"), "Unknown replacement zone", "The target zone must be known before replacing an existing instance.")
		}
		return diags
	}
	zones, err := r.client.ListZones(ctx)
	if err != nil {
		diags.AddAttributeError(path.Root("zone"), "Failed to verify availability zone", err.Error())
		return diags
	}
	for _, target := range zones {
		if target.Name == zone.ValueString() {
			if !target.Available {
				diags.AddAttributeError(path.Root("zone"), "Availability zone disabled", fmt.Sprintf("Enable zone %q or choose an available zone before applying.", target.Name))
			}
			return diags
		}
	}
	diags.AddAttributeError(path.Root("zone"), "Unknown availability zone", fmt.Sprintf("Zone %q does not exist on the selected daemon. Check the names returned by multipass zones.", zone.ValueString()))
	return diags
}

func nullableZone(zone string) types.String {
	if zone == "" {
		return types.StringNull()
	}
	return types.StringValue(zone)
}

// Only a positive daemon listing confirms an outage; other read errors remain errors.
func unavailableInstance(ctx context.Context, client multipasscli.Client, name string) *models.Instance {
	instances, err := client.ListInstances(ctx, true)
	if err != nil {
		return nil
	}
	for _, instance := range instances {
		if instance.Name == name && strings.EqualFold(instance.State, "Unavailable") {
			return &instance
		}
	}
	return nil
}
