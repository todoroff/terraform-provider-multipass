package provider

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/todoroff/terraform-provider-multipass/internal/models"
)

// Multipass attaches launch mounts in the client after the daemon creates
// the VM. An interrupted launch may have attached only some of them.
func (r *instanceResource) recoverLaunchMounts(ctx context.Context, state *instanceResourceModel) error {
	requested := state.Mounts
	state.Mounts = []mountConfigModel{}
	name := state.Name.ValueString()
	instance, err := r.client.GetInstance(ctx, name)
	if err != nil {
		return fmt.Errorf("inspecting mounts on %q: %w", name, err)
	}
	attached := make(map[string]models.Mount, len(instance.Mounts))
	for _, mount := range instance.Mounts {
		attached[r.mountTarget(mount.InstancePath)] = mount
	}
	for _, config := range requested {
		mount := mountConfigToModel(config)
		target := r.mountTarget(mount.InstancePath)
		if existing, ok := attached[target]; ok {
			if !sameMountSource(existing.HostPath, mount.HostPath) || existing.ReadOnly != mount.ReadOnly {
				return fmt.Errorf("mount target %q on %q is already in use by %q", target, name, existing.HostPath)
			}
		} else {
			if err := r.client.Mount(ctx, name, mount); err != nil {
				return fmt.Errorf("mounting %q on %q at %q: %w", mount.HostPath, name, target, err)
			}
			attached[target] = mount
		}
		state.Mounts = append(state.Mounts, config)
	}
	return nil
}

func sameMountSource(reported, configured string) bool {
	if reported == "" || configured == "" {
		return false
	}
	a, errA := filepath.Abs(reported)
	b, errB := filepath.Abs(configured)
	return errA == nil && errB == nil && (a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b))
}
