---
page_title: "multipass_instance Resource - multipass"
description: "Manage the lifecycle, allocations, networks, and mounts of a Multipass instance."
---

# multipass_instance (Resource)

Manages the lifecycle of a Canonical Multipass instance via the Multipass CLI. The resource launches instances, tracks their status, and optionally designates an instance as primary.

## Example Usage

```hcl
resource "multipass_instance" "dev" {
  name   = "dev-box"
  image  = "lts"
  cpus   = 2
  memory = "4G"
  disk   = "15G"

  cloud_init_file = "${path.module}/cloud-init.yaml"

  networks {
    name = "Wi-Fi"
  }

  mounts {
    host_path     = "/home/USERNAME/projects"
    instance_path = "/workspace"
  }

  primary      = true
  auto_recover = true

  timeouts {
    create = "20m"
  }
}
```

Inline cloud-init can be supplied directly from Terraform expressions:

```hcl
resource "multipass_instance" "inline" {
  name   = "dev-inline"
  image  = "24.04"

  cloud_init = file("${path.module}/cloud-init.yaml")
}
```

For dynamic cloud-init content, render a template using `templatefile`:

```hcl
locals {
  rendered_cloud_init = templatefile("${path.module}/cloud-init.tpl", {
    username = "ci-runner"
    motd     = "Runner ready!"
  })
}

resource "multipass_instance" "templated" {
  name   = "dev-templated"
  image  = "24.04"
  cpus   = 2

  cloud_init = local.rendered_cloud_init
}
```

See `examples/cloud-init-lab` for a full template-driven setup.

## Argument Reference

| Name              | Type    | Required | Description |
| ----------------- | ------- | -------- | ----------- |
| `name`            | String  | Yes      | Multipass instance name. Forces recreation. |
| `zone`            | String  | No       | Availability-zone name such as `zone2`. Numeric indices are rejected. Requires CLI and daemon >= 1.17. Omission chooses automatically at creation and retains placement afterward. Explicit changes force recreation. |
| `image`           | String  | No       | Image alias/name. Defaults to provider `default_image` or `lts`. Forces recreation. |
| `cpus`            | Number  | No       | Positive virtual CPU count. Defaults to 1 at creation; omission retains the current allocation. Changes follow `resize_policy`. |
| `memory`          | String  | No       | Memory allocation (`1G`, `512M`, or bytes). Defaults to `1G` at creation; omission retains the current allocation. Changes follow `resize_policy`. |
| `disk`            | String  | No       | Disk allocation (e.g., `15G` or bytes). Defaults to `5G` at creation; omission retains the current allocation. In-place changes only permit growth. |
| `resize_policy`   | String  | No       | `in_place` (default) resizes the existing instance; `replace` recreates it when CPU, memory, or disk allocations change. |
| `cloud_init_file` | String  | No       | Path to cloud-init YAML applied at launch. Mutually exclusive with `cloud_init`. Forces recreation. |
| `cloud_init`      | String  | No       | Inline cloud-init YAML applied at launch. Mutually exclusive with `cloud_init_file`. Forces recreation. |
| `primary`         | Bool    | No       | If true, mark instance as Multipass primary. |
| `auto_recover`    | Bool    | No       | Attempt to `multipass recover` if the instance is soft-deleted outside Terraform. |
| `auto_start_on_recover` | Bool | No    | If true, automatically start the instance after a successful `auto_recover`. |
| `wait_for_cloud_init` | Bool | No     | Wait for cloud-init to finish after launch before marking the resource as created. Useful when downstream resources depend on packages or configuration applied by cloud-init. |
| `networks`        | Block   | No       | Optional repeated block configuring host networks. Attributes: `name` (required), `mode`, `mac`. |
| `mounts`          | Block   | No       | Optional repeated block configuring host mounts. Attributes: `host_path`, `instance_path`, `read_only`. |
| `timeouts`        | Block   | No       | Per-operation timeouts (`create`, `read`, `update`, `delete`). Accepts duration strings like `"20m"` or `"1h"`. Falls back to the provider `command_timeout` when not set. |

## Behavior

### Primary instance

`primary = true` sets the local Multipass client's primary name. Refresh checks this setting for an instance previously marked primary, so a change can be corrected in place. If setting the primary name fails during creation and the requested name cannot be confirmed, the provider reports an error and retains the VM in state. Terraform may plan to replace that VM on the next apply. Review the plan before retrying.

### Availability zones

Zone placement is read back during refresh and import. Older versions return null. Adding this attribute to existing state does not replace a VM unless explicitly configured placement differs. An `Unavailable` instance remains managed and retains its last known allocations; auto-recovery does not apply to zone outages. Re-enable the zone before updating the instance. See the [1.17 guide](../guides/multipass-1.17.md).

### Resizing

```hcl
resource "multipass_instance" "dev" {
  name          = "dev-box"
  cpus          = 4
  memory        = "8G"
  disk          = "30G"
  resize_policy = "in_place" # Default; use "replace" to rebuild on size changes.
}
```

| Policy | CPU or memory change | Disk growth | Disk shrink |
| --- | --- | --- | --- |
| `in_place` | Resize the existing VM | Expand the existing disk | Reject before stopping or modifying the VM |
| `replace` | Recreate the VM | Recreate the VM | Recreate with the smaller disk |

In-place resizing gracefully stops a running instance, changes its allocations, and restarts it. This causes downtime. An instance that was already stopped remains stopped. Suspended and transitional instances must be started or stopped before resizing. Equivalent sizes, such as `1G` and `1024M`, do not cause a resize or replacement. Changing only `resize_policy` also leaves the VM running or stopped as it was.

**Upgrade behavior:** CPU, memory, and disk changes now default to in-place resizing. Set `resize_policy = "replace"` to retain the previous replacement behavior. Replacement removes the existing VM and its data through Terraform's normal lifecycle; `lifecycle.prevent_destroy` can block it. Name, image, networks, and cloud-init changes still require replacement regardless of the resize policy.

Removing `cpus`, `memory`, or `disk` from an existing resource keeps its allocation. If an omitted allocation changes after planning, the provider stops the update before modifying the VM. Run a fresh plan to pick up the current allocation.

Refresh and import read configured allocations from Multipass, including while stopped. Sizes support bytes and binary units (`K`, `M`, `G`, `T`, including `KB`/`KiB` forms). Decimal unit values are floored to whole bytes. Values must be positive and fit in a signed 64-bit byte count. Multipass may impose additional driver or image limits.

**Readback precision:** Multipass currently rounds memory and disk settings to one decimal place, even with `get --raw`. The provider retains a known configured size when it matches that rounded report. Newly discovered sizes, including imports, are recorded as byte estimates derived from the report. External changes within the same rounding interval cannot be detected. Disk-shrink preflight uses the retained allocation or reported estimate; Multipass independently rejects any shrink that this limited readback cannot identify.

The policy must be known during planning when sizing may change. In-place disk shrink fails during apply preflight, before any mutation. To request a smaller replacement disk, set `resize_policy = "replace"` or explicitly request replacement with Terraform's `-replace` option.

The resize uses `timeouts.update`, falling back to `command_timeout`. If a command fails, the provider stops further changes and records successful allocations. It attempts to restart an originally running VM if it is confirmed stopped, allowing up to 60 additional seconds for recovery and allocation readback. Request cancellation is respected. The original failure and any recovery failures are reported; the provider never automatically falls back to replacement or shrinks allocations to roll back. Run a fresh plan before retrying.

Disk allocation growth does not guarantee the guest partition and filesystem have expanded. If the guest still reports the old capacity, expand them inside the VM as described in [Multipass's instance modification guide](https://canonical.com/multipass/docs/latest/how-to-guides/manage-instances/modify-an-instance/).

### Mounts and cloud-init

Both `mounts.host_path` and `mounts.instance_path` must be non-empty. Each target must be unique after path normalization. For example, `/data` and `/data/` refer to the same target. On Multipass 1.17+, `project` and `/home/ubuntu/project` also refer to the same target. Starting with daemon 1.17.1, `~/project` is another spelling of that path.

Use forward slashes in `instance_path` for portability. The provider treats backslashes as separators for local Windows daemons and remote daemons reporting a `+win` version. On POSIX daemons a backslash can be part of a filename.

For the default local daemon, the provider checks filesystem identity when mount source paths differ. This recognizes symlinked paths and distinguishes separate directories whose names differ only in case, including on Windows. With `server_address` or `MULTIPASS_SERVER_ADDRESS` set, use the canonical source path on the daemon host, including its exact capitalization. Remote source comparisons are case-sensitive even on a Windows client. Symlinks on the Terraform host may point elsewhere.

When the mount configuration changes, the provider checks all configured targets and restores any missing mounts. A retry skips removals that already succeeded and reuses matching mounts. If a target belongs to another source, the update stops and leaves that mount intact. Other mounts, including the primary instance's automatic home mount, stay in place.

The provider rejects colons in `instance_path`. Windows drive letters are valid in `host_path`. **Do not pass a legacy target containing a colon to `multipass umount`** because the CLI can interpret it as a request to unmount every directory on the VM. If you cannot remove just the affected definition, provision a separate VM with a colon-free target, copy the guest data, and verify all mounts before retiring the old VM.

Before upgrading to 1.17.1 or later, check `multipass info` for relative mount keys such as `project`. Remove those blocks and apply on the original daemon, then add them back with absolute guest paths. Daemon 1.17.1 expands the argument to `umount` before lookup and cannot address a saved relative key individually. If already upgraded, Terraform retains that mount on removal failure. Use the same separate-VM migration if targeted removal is unavailable.

Daemon 1.17.0 stored `~/project` as `/home/ubuntu/~/project`. After an upgrade, the provider recognizes this literal path for a matching existing mount. To configure both locations, use the absolute spellings `/home/ubuntu/~/project` and `/home/ubuntu/project`. If both paths are present and ownership is ambiguous, inspect them and resolve the ambiguity before retrying.

If an upgrade leaves multiple daemon entries for the same target, resolve the ambiguity before managing that target. Duplicate entries for unrelated mounts do not block changes. When the daemon version is unknown, the provider retains recorded mounts and stops changes that depend on resolving a relative target or interpreting backslashes on a custom daemon. Check `multipass version` and retry.

Multipass hides saved mount definitions while `local.privileged-mounts` is disabled. The provider checks an empty report again with mounts enabled. It also checks a fresh report after every unmount. If the zone is unavailable, re-enable it before retrying.

If a mount or unmount command fails after starting, the provider allows up to 30 additional seconds to check the result, subject to request cancellation. The same recovery check runs if the provider cannot read the mount report after a successful unmount. The update still reports the original error and records confirmed changes so you can retry or revert the configuration.

If the target remains attached or the provider cannot confirm removal, Terraform retains the recorded mount. If verification keeps failing, check `multipass info` before reverting. Terraform can show no changes even when the mount is missing.

After a launch timeout, the provider checks the recovered VM for configured mounts and attaches missing ones. If the mount list cannot be read or a target is already occupied by another source, creation reports an error and retains the VM for cleanup.

`mounts.read_only` must be `false` or omitted. The Multipass CLI does not support read-only mounts; setting it to `true` is rejected before launch. A `:ro` suffix is a literal part of a Multipass mount path, not a permissions option.

Creation refuses names that already exist; import those instances explicitly. If launch fails after creating a VM (for example, while mounting), the provider retains it in state and reports the original error so Terraform can replace or destroy it. Do not concurrently create the same instance name outside Terraform.

With `wait_for_cloud_init = true`, a cloud-init failure or timeout fails creation and blocks dependent resources. The created VM remains recorded in Terraform state so it can be destroyed or replaced on retry. Exit code 2 is accepted with a Terraform warning only when cloud-init reports `status: done`, an empty `errors` list, and only `WARNING`/`DEPRECATED` messages in `recoverable_errors`. This allows completed provisioning with warnings, such as Fedora's hostname warning, while module errors, higher-severity messages, and unrecognized results still fail creation.

After a launch timeout, the provider allows up to five additional minutes to find the created VM and finish cloud-init. Both steps share that recovery deadline and respect request cancellation.

The initial wait uses `cloud-init status --wait` for compatibility with older guests. JSON status is requested only after exit code 2, using the remaining create or recovery timeout. A failed status query still fails creation.

Recognized SSH socket disconnects during these status checks are retried once per second within the active create or recovery timeout, allowing cloud-init reboots to finish. Cancellation stops retries. Authentication errors, other CLI failures, and actual provisioning errors remain failures; provisioning commands are never rerun by this retry.

## Attributes Reference

| Name             | Description |
| ---------------- | ----------- |
| `id`             | Instance name. |
| `ipv4`           | List of IPv4 addresses. |
| `state`          | Instance state (`Running`, `Stopped`, etc.). |
| `release`        | OS release running inside the VM. |
| `image_release`  | Image release metadata from Multipass. |
| `snapshot_count` | Number of snapshots recorded. |
| `last_updated`   | RFC3339 timestamp of last refresh. |

## Import

Existing instances can be imported by name:

```bash
terraform import multipass_instance.dev dev-box
```
