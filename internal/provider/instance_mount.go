package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	guestpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-version"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

const mountHome = "/home/ubuntu"

var (
	absoluteMountTargetsSince = version.Must(version.NewVersion("1.17.0"))
	expandedMountTargetsSince = version.Must(version.NewVersion("1.17.1"))
)

// A 1.17.0 daemon stored "~" literally. An upgrade leaves existing keys
// intact, so keep that spelling as a candidate only for recorded mounts.
func (r *instanceResource) mountTargetKeys(raw string) (current, legacy string) {
	target := raw
	// Windows daemons store native separators as slashes. A Windows client
	// can also target a POSIX daemon where a backslash is a literal character.
	if strings.HasSuffix(r.versions.Daemon, "+win") || (!r.customServer && runtime.GOOS == "windows") {
		target = strings.ReplaceAll(target, "\\", "/")
	}
	if !guestpath.IsAbs(target) {
		daemon, err := version.NewVersion(r.versions.Daemon)
		if err == nil && daemon.GreaterThanOrEqual(absoluteMountTargetsSince) {
			literal := guestpath.Join(mountHome, target)
			// Multipass tests the original spelling before converting separators.
			if daemon.GreaterThanOrEqual(expandedMountTargetsSince) && (raw == "~" || strings.HasPrefix(raw, "~/")) {
				expanded := guestpath.Join(mountHome, target[1:])
				if expanded != literal {
					return expanded, literal
				}
			}
			return literal, ""
		}
	}
	return guestpath.Clean(target), ""
}

func (r *instanceResource) mountTarget(raw string) string {
	target, _ := r.mountTargetKeys(raw)
	return target
}

func (r *instanceResource) recordedMountTarget(config mountConfigModel, attached map[string]models.Mount) string {
	target, legacy := r.mountTargetKeys(config.InstancePath.ValueString())
	if legacy != "" && r.sameMountSourceAndMode(attached[legacy], mountConfigToModel(config)) {
		return legacy
	}
	return target
}

// A target identifies one daemon mount, even when two blocks use the same source.
func (r *instanceResource) validateMountTargets(mounts []mountConfigModel) diag.Diagnostics {
	var diags diag.Diagnostics
	seen := make(map[string]int, len(mounts))
	for i, mount := range mounts {
		if !hasStringValue(mount.InstancePath) {
			continue
		}
		if strings.Contains(mount.InstancePath.ValueString(), ":") {
			diags.AddAttributeError(path.Root("mounts").AtListIndex(i).AtName("instance_path"), "Invalid mount target",
				"The instance path cannot contain a colon. Multipass cannot safely unmount that target individually.")
			continue
		}
		target, legacy := r.mountTargetKeys(mount.InstancePath.ValueString())
		for _, key := range []string{target, legacy} {
			if key == "" {
				continue
			}
			if previous, ok := seen[key]; ok {
				diags.AddAttributeError(path.Root("mounts").AtListIndex(i).AtName("instance_path"), "Duplicate mount target",
					fmt.Sprintf("This path and mounts[%d].instance_path can both refer to %q. Use distinct absolute guest paths.", previous, key))
				break
			}
			seen[key] = i
		}
	}
	return diags
}

// Configuration validators defer unknown values. Check the resolved plan
// before launching a VM or changing any existing VM settings.
func (r *instanceResource) validateMounts(mounts []mountConfigModel) diag.Diagnostics {
	diags := r.validateMountTargets(mounts)
	for i, mount := range mounts {
		p := path.Root("mounts").AtListIndex(i)
		if !hasStringValue(mount.HostPath) {
			diags.AddAttributeError(p.AtName("host_path"), "Invalid mount source", "The host path must be known and non-empty.")
		}
		if !hasStringValue(mount.InstancePath) {
			diags.AddAttributeError(p.AtName("instance_path"), "Invalid mount target", "The instance path must be known and non-empty.")
		}
		if mount.ReadOnly.ValueBool() {
			diags.AddAttributeError(p.AtName("read_only"), "Unsupported read-only mount", "The Multipass CLI does not support read-only mounts. Set read_only to false or omit it.")
		}
	}
	return diags
}

// Multipass attaches launch mounts in the client after the daemon creates
// the VM. An interrupted launch may have attached only some of them.
func (r *instanceResource) recoverLaunchMounts(ctx context.Context, state *instanceResourceModel) error {
	requested := state.Mounts
	state.Mounts = []mountConfigModel{}
	return r.applyMountChanges(ctx, ctx, state, requested)
}

func (r *instanceResource) inspectMounts(ctx context.Context, state *instanceResourceModel, desired []mountConfigModel) (map[string]models.Mount, error) {
	name := state.Name.ValueString()
	// With privileged mounts disabled, info hides persisted definitions.
	// Only trust an empty report if mounts were enabled before and after it.
	var instance *models.Instance
	for range 2 {
		var err error
		instance, err = r.client.GetInstance(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("inspecting mounts on %q: %w", name, err)
		}
		if strings.EqualFold(instance.State, "Unavailable") {
			return nil, fmt.Errorf("cannot verify mounts on %q while its zone is unavailable. Re-enable the zone and retry", name)
		}
		if len(instance.Mounts) != 0 {
			break
		}
		enabled, err := r.client.MountsEnabled(ctx)
		if err != nil {
			return nil, fmt.Errorf("checking local.privileged-mounts: %w", err)
		}
		if !enabled {
			return nil, fmt.Errorf("cannot verify mounts on %q while local.privileged-mounts is disabled", name)
		}
	}
	// Legacy and absolute keys for the same target can coexist after an
	// upgrade. Only an ambiguity affecting a managed target blocks the change.
	const unknownVersion = "cannot resolve mount target %q without a known Multipass daemon version. Check 'multipass version' and retry"
	_, versionErr := version.NewVersion(r.versions.Daemon)
	managed := make(map[string]bool, len(state.Mounts)+len(desired))
	var tildeMounts []mountConfigModel
	for _, configs := range [][]mountConfigModel{state.Mounts, desired} {
		for _, config := range configs {
			raw := config.InstancePath.ValueString()
			target, legacy := r.mountTargetKeys(raw)
			// A backslash can change the target even for absolute paths.
			// Check the original spelling, since cleaning can hide it.
			if versionErr != nil && (!guestpath.IsAbs(target) || r.customServer && strings.Contains(raw, "\\")) {
				return nil, fmt.Errorf(unknownVersion, raw)
			}
			managed[target] = true
			if legacy != "" {
				managed[legacy] = true
				tildeMounts = append(tildeMounts, config)
			}
		}
	}
	attached := make(map[string]models.Mount, len(managed))
	for _, mount := range instance.Mounts {
		target := r.mountTarget(mount.InstancePath)
		// An absolute configuration can also refer to a legacy relative key.
		if versionErr != nil && !guestpath.IsAbs(target) &&
			(managed[guestpath.Join(mountHome, target)] || managed[guestpath.Join(mountHome, strings.TrimPrefix(target, "~/"))]) {
			return nil, fmt.Errorf(unknownVersion, target)
		}
		if !managed[target] {
			continue
		}
		if previous, ok := attached[target]; ok {
			return nil, fmt.Errorf("cannot distinguish mount targets %q and %q reported by %q", previous.InstancePath, mount.InstancePath, name)
		}
		attached[target] = mount
	}
	// A matching literal path can belong to a recorded pre-upgrade mount.
	// Never create a second candidate or guess between two live ones.
	for _, config := range tildeMounts {
		current, legacy := r.mountTargetKeys(config.InstancePath.ValueString())
		if r.sameMountSourceAndMode(attached[legacy], mountConfigToModel(config)) &&
			(attached[current].InstancePath != "" || !slices.Contains(state.Mounts, config)) {
			return nil, fmt.Errorf("cannot distinguish mount %q from %q on %q. Inspect the literal path and use explicit absolute mount paths", legacy, current, name)
		}
	}
	return attached, nil
}

func (r *instanceResource) dropMissingMounts(state *instanceResourceModel, attached map[string]models.Mount) {
	state.Mounts = slices.DeleteFunc(state.Mounts, func(config mountConfigModel) bool {
		_, present := attached[r.recordedMountTarget(config, attached)]
		return !present
	})
}

// A mount or unmount that never started cannot have changed the daemon.
func (r *instanceResource) reconcileMountFailure(requestCtx context.Context, state *instanceResourceModel, addition *mountConfigModel, cause error) error {
	if errors.Is(cause, multipasscli.ErrNotStarted) {
		return cause
	}
	return r.reconcileMountState(requestCtx, state, addition, cause)
}

// A retry may revert the configuration. Record the confirmed outcome before
// returning the original error, even if the update deadline has passed.
func (r *instanceResource) reconcileMountState(requestCtx context.Context, state *instanceResourceModel, addition *mountConfigModel, cause error) error {
	if requestCtx.Err() != nil {
		return cause
	}
	ctx, cancel := context.WithTimeout(requestCtx, 30*time.Second)
	defer cancel()
	var desired []mountConfigModel
	if addition != nil {
		desired = []mountConfigModel{*addition}
	}
	attached, err := r.inspectMounts(ctx, state, desired)
	if err != nil {
		return fmt.Errorf("%w (could not confirm mount changes: %v)", cause, err)
	}
	r.dropMissingMounts(state, attached)
	if addition != nil {
		mount := mountConfigToModel(*addition)
		if r.sameMountSourceAndMode(attached[r.mountTarget(mount.InstancePath)], mount) {
			state.Mounts = append(state.Mounts, *addition)
		}
	}
	return cause
}

func (r *instanceResource) applyMountChanges(requestCtx, ctx context.Context, state *instanceResourceModel, desired []mountConfigModel) error {
	if slices.Equal(state.Mounts, desired) {
		return nil
	}
	name := state.Name.ValueString()
	attached, err := r.inspectMounts(ctx, state, desired)
	if err != nil {
		return err
	}
	// Compute additions from confirmed mounts. A missing target must be
	// restored even when its configuration is unchanged.
	r.dropMissingMounts(state, attached)
	// Older state may contain two spellings of a target that is still wanted.
	replacements := make(map[string]mountConfigModel, len(desired))
	for _, config := range desired {
		replacements[r.mountTarget(config.InstancePath.ValueString())] = config
	}
	for _, config := range mountDifference(state.Mounts, desired) {
		target := r.recordedMountTarget(config, attached)
		existing, ok := attached[target]
		if !ok {
			continue // Already detached under another spelling.
		}
		replacement, wanted := replacements[target]
		if !wanted || !r.sameMountSourceAndMode(existing, mountConfigToModel(replacement)) {
			// Different sources at legacy relative and absolute keys can now
			// share a target. Either recorded source may be the surviving mount.
			owned := slices.ContainsFunc(state.Mounts, func(current mountConfigModel) bool {
				return r.recordedMountTarget(current, attached) == target &&
					r.sameMountSourceAndMode(existing, mountConfigToModel(current))
			})
			if !owned {
				return fmt.Errorf("refusing to unmount %q on %q: it now belongs to %q", target, name, existing.HostPath)
			}
			// 1.17.1 also expands relative arguments to umount, so the daemon
			// cannot look up a retained relative key by its original name.
			if !guestpath.IsAbs(existing.InstancePath) {
				if daemon, err := version.NewVersion(r.versions.Daemon); err == nil && daemon.GreaterThanOrEqual(expandedMountTargetsSince) {
					return fmt.Errorf("Multipass daemon %s cannot unmount the legacy relative key %q on %q by name. Remove it with the original daemon before upgrading or migrate the VM with absolute mount paths", r.versions.Daemon, existing.InstancePath, name)
				}
			}
			if err := r.client.Unmount(ctx, name, existing); err != nil {
				return r.reconcileMountFailure(requestCtx, state, nil, fmt.Errorf("unmounting %q on %q: %w", existing.InstancePath, name, err))
			}
			// A zone outage can make the daemon skip umount but report success.
			attached, err = r.inspectMounts(ctx, state, desired)
			if err != nil {
				// Even if the inspection never started, umount already ran.
				cause := fmt.Errorf("confirming unmount of %q on %q: %w", existing.InstancePath, name, err)
				return r.reconcileMountState(requestCtx, state, nil, cause)
			}
			if _, present := attached[target]; present {
				return fmt.Errorf("mount target %q on %q is still attached after umount. Check the instance and retry", existing.InstancePath, name)
			}
			// Every spelling of the detached target is now missing, including
			// any retained block that must be mounted again below.
			r.dropMissingMounts(state, attached)
			continue
		}
		// Record the confirmed attachment once before another mount can fail.
		state.Mounts = slices.DeleteFunc(state.Mounts, func(current mountConfigModel) bool {
			return r.recordedMountTarget(current, attached) == target
		})
		state.Mounts = append(state.Mounts, replacement)
	}
	// A retained target may have been reassigned outside Terraform.
	for _, config := range state.Mounts {
		mount := mountConfigToModel(config)
		target := r.recordedMountTarget(config, attached)
		if !r.sameMountSourceAndMode(attached[target], mount) {
			return fmt.Errorf("mount target %q on %q is now in use by %q", target, name, attached[target].HostPath)
		}
	}
	for _, config := range mountDifference(desired, state.Mounts) {
		mount := mountConfigToModel(config)
		target := r.mountTarget(mount.InstancePath)
		if existing, ok := attached[target]; ok {
			if !r.sameMountSourceAndMode(existing, mount) {
				return fmt.Errorf("mount target %q on %q is already in use by %q", target, name, existing.HostPath)
			}
		} else {
			if err := r.client.Mount(ctx, name, mount); err != nil {
				return r.reconcileMountFailure(requestCtx, state, &config, fmt.Errorf("mounting %q on %q at %q: %w", mount.HostPath, name, target, err))
			}
			attached[target] = mount
		}
		state.Mounts = append(state.Mounts, config)
	}
	return nil
}

func (r *instanceResource) sameMountSourceAndMode(reported, configured models.Mount) bool {
	if reported.HostPath == "" || configured.HostPath == "" || reported.ReadOnly != configured.ReadOnly {
		return false
	}
	if reported.HostPath == configured.HostPath {
		return true
	}
	configuredPath, err := filepath.Abs(configured.HostPath)
	if err != nil {
		return false
	}
	// The CLI sends an absolute source. With a custom daemon, compare
	// its report verbatim, without local case folding or symlink resolution.
	if r.customServer {
		return reported.HostPath == configuredPath || reported.HostPath == filepath.ToSlash(configuredPath)
	}
	reportedPath, err := filepath.Abs(reported.HostPath)
	if err != nil {
		return false
	}
	if reportedPath == configuredPath {
		return true
	}
	// Let the filesystem decide whether case variants and symlinks refer
	// to the same source. Even on Windows, case sensitivity can vary by directory.
	actual, err := os.Stat(reportedPath)
	if err != nil {
		return false
	}
	source, err := os.Stat(configuredPath)
	return err == nil && os.SameFile(actual, source)
}
