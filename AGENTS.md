# Terraform Multipass Provider

Provider source: `todoroff/multipass`
Requires: Multipass CLI >= 1.13 installed on the Terraform host.
This provider shells out to the `multipass` CLI — there is no REST API.

## Quick Start

```hcl
terraform {
  required_providers {
    multipass = {
      source = "todoroff/multipass"
    }
  }
}

provider "multipass" {}

resource "multipass_instance" "dev" {
  name   = "dev-box"
  image  = "lts"
  cpus   = 2
  memory = "4G"
  disk   = "15G"
}
```

## Provider Configuration

| Argument          | Default       | Description                                          |
|-------------------|---------------|------------------------------------------------------|
| `multipass_path`  | `"multipass"` | Path to the `multipass` binary.                      |
| `server_address`  | Environment / CLI default | Daemon address such as `host:50051`; overrides `MULTIPASS_SERVER_ADDRESS` for this provider configuration. |
| `command_timeout` | `600`         | CLI command timeout in seconds. Must be > 0.         |
| `default_image`   | `"lts"`       | Fallback image when instance omits `image`.          |

For remote hosts, install the CLI on the Terraform machine, configure a reachable daemon endpoint, establish TLS trust, and authenticate the same CLI user with that daemon. Multipass 1.16 uses an application-specific CA bundle and the CLI's TLS server name is `localhost`; see [the remote-host guide](docs/guides/remote-hosts.md) for the tested SSH tunnel setup and trust requirements. Provider aliases can select different addresses concurrently. Omitted/null addresses inherit `MULTIPASS_SERVER_ADDRESS`; an unset/empty environment variable uses the CLI's local default. Explicit addresses must be non-empty, contain no whitespace or NUL characters, and be known before provider configuration. See [the two-host example](examples/remote-hosts/main.tf).

## Resources

### multipass_instance

Manages VM lifecycle. Full schema: [docs/resources/instance.md](docs/resources/instance.md)

**Arguments:** `name` (required), `image`, `cpus`, `memory`, `disk`, `resize_policy`, `cloud_init_file`, `cloud_init`, `primary`, `auto_recover`, `auto_start_on_recover`, `wait_for_cloud_init`.

**Availability zones (1.17+):** Optional/computed `zone` selects placement; changing an explicit zone forces recreation regardless of resize policy. Omission lets Multipass choose on creation and retains placement afterward. Refresh/import discover the actual zone; older versions return null. Explicit placement and zone discovery require both client and daemon >= 1.17. Unavailable instances remain tracked with last known allocations and are not auto-recovered; re-enable their zone before updates. See [the 1.17 guide](docs/guides/multipass-1.17.md).
**Nested blocks:** `networks` (name, mode, mac), `mounts` (host_path, instance_path, read_only), `timeouts`.
**Computed:** `id`, `ipv4`, `state`, `release`, `image_release`, `snapshot_count`, `last_updated`.

Key behaviors:
- `resize_policy = "in_place"` (default) resizes CPU/memory and grows disk on the existing VM, gracefully stopping and restarting it only if it was running. Already stopped VMs remain stopped; suspended or transitional VMs must first be started or stopped.
- `resize_policy = "replace"` retains the previous behavior of replacing the VM when CPU/memory/disk allocations change, including disk shrink. Changing only the policy does not restart or replace the VM.
- In-place disk shrink is rejected during apply before any mutation. Resizing never silently falls back to replacement.
- Omitting or removing `cpus`, `memory`, or `disk` retains existing allocations. New instances default to 1 CPU, 1G memory, and 5G disk. Refresh/import read daemon allocations; equivalent size spellings do not trigger a resize or replacement.
- Multipass rounds size settings even with `get --raw`. Preserve known configured sizes that match its rounded report; imported/newly discovered values are estimates, and external changes inside the same rounding interval are not detectable.
- `name`, `image`, `cloud_init`, `cloud_init_file`, `networks` changes **force recreation**, regardless of resize policy.
- `cloud_init` and `cloud_init_file` are **mutually exclusive**.
- `memory` and `disk` accept positive byte counts or binary size strings such as `"512M"`, `"4G"`, `"1T"`, and `"1.5GiB"`, with overflow validation. Guest filesystem expansion can require a separate step after disk growth.
- Resize failures retain confirmed allocation changes and report the original error. Recovery attempts to restart an originally running, confirmed-stopped VM and read allocations within 60 additional seconds, respecting request cancellation. Use `timeouts.update` to control the normal resize deadline.
- `mounts` can be added/removed **in place** without recreation.
- Import by instance name: `terraform import multipass_instance.dev dev-box`

```hcl
resource "multipass_instance" "app" {
  name   = "my-app"
  image  = "24.04"
  cpus   = 4
  memory = "8G"
  disk   = "30G"

  cloud_init_file     = "${path.module}/cloud-init.yaml"
  wait_for_cloud_init = true

  networks {
    name = "Wi-Fi"
  }

  mounts {
    host_path     = "/home/user/src"
    instance_path = "/workspace"
  }

  auto_recover = true

  timeouts {
    create = "20m"
  }
}
```

For dynamic cloud-init, use `cloud_init` with `templatefile()`:

```hcl
resource "multipass_instance" "runner" {
  name       = "ci-runner"
  cloud_init = templatefile("${path.module}/cloud-init.tpl", {
    username = "ci-runner"
  })
}
```

### multipass_alias

Host-side command alias for an instance. Full schema: [docs/resources/alias.md](docs/resources/alias.md)

**Arguments:** `name` (required, recreate on change), `instance` (required), `command` (required), `working_directory` (optional, wraps command with `cd`).

```hcl
resource "multipass_alias" "shell" {
  name              = "app-shell"
  instance          = multipass_instance.app.name
  command           = "bash"
  working_directory = "/workspace"
}
```

Import: `terraform import multipass_alias.shell app-shell`

### multipass_snapshot

Named snapshot of a stopped instance. Full schema: [docs/resources/snapshot.md](docs/resources/snapshot.md)

**Arguments:** `instance` (required), `name` (optional, auto-generated if omitted), `comment` (optional). Both `name` and `comment` force recreation.
**Computed:** `id` as `<instance>.<snapshot>`.

The target instance **must be stopped** or the snapshot operation fails.

```hcl
resource "multipass_snapshot" "backup" {
  instance = "my-app"
  name     = "pre-upgrade"
  comment  = "Before major upgrade"
}
```

Import: `terraform import multipass_snapshot.backup my-app.pre-upgrade`

### multipass_file_upload

Transfer files or inline content into an instance. Full schema: [docs/resources/file_upload.md](docs/resources/file_upload.md)

**Arguments:** `instance` (required), `destination` (required), `source` or `content` (exactly one required), `recursive`, `create_parents`.
**Computed:** `content_hash` (SHA256, drives update detection), `resolved_destination`, `directory`.

- Changing `instance` or `destination` forces recreation.
- Updates re-transfer when `content_hash` changes.
- Destroy removes only the recorded owned path; files use nonrecursive deletion. Older recursive state remains usable without re-import; ambiguous remote files are retained on destroy with a warning until a successful update records ownership. See the upload guide.

```hcl
resource "multipass_file_upload" "config" {
  instance    = multipass_instance.app.name
  destination = "/home/ubuntu/app.conf"
  source      = "${path.module}/files/app.conf"
}

resource "multipass_file_upload" "env" {
  instance    = multipass_instance.app.name
  destination = "/home/ubuntu/.env"
  content     = "DB_HOST=${multipass_instance.db.ipv4[0]}"
}
```

Import: `terraform import multipass_file_upload.config my-app:/home/ubuntu/app.conf`

### multipass_file_download

Copy files from an instance to the host. Full schema: [docs/resources/file_download.md](docs/resources/file_download.md)

**Arguments:** `instance`, `source`, `destination` (all required, all force recreation), `recursive`, `create_parents`, `overwrite`, `triggers` (map, forces re-download on change).
**Computed:** `content_hash`.

- Destroy removes the local destination.
- **Cannot be imported.**

```hcl
resource "multipass_file_download" "logs" {
  instance    = multipass_instance.app.name
  source      = "/var/log/cloud-init.log"
  destination = "${path.module}/downloads/cloud-init.log"

  triggers = {
    refresh = multipass_instance.app.last_updated
  }
}
```

## Data Sources

### multipass_zones

Lists zones, sorted by name, with `name`, `available` (boolean), and `subnet`. Optional `name` is an exact filter. Requires client and daemon >= 1.17. Read-only; does not create or toggle zones. Full schema: [docs/data-sources/zones.md](docs/data-sources/zones.md).

### multipass_images

Enumerate launchable images/blueprints. Full schema: [docs/data-sources/images.md](docs/data-sources/images.md)

Multipass 1.17 adds Debian/Fedora images and removes blueprints. The existing image argument accepts their aliases; `kind = "blueprint"` returns no entries on 1.17 while remaining supported on older versions.

**Filters (all optional, combinable):** `name` (exact), `alias`, `kind` (`"image"` / `"blueprint"`), `query` (substring).
**Returns:** list `images` with `name`, `aliases`, `os`, `release`, `remote`, `version`, `description`, `kind`.

```hcl
data "multipass_images" "lts" {
  alias = "lts"
}
# Use: data.multipass_images.lts.images[0].name
```

### multipass_networks

List host networks for bridged networking. Full schema: [docs/data-sources/networks.md](docs/data-sources/networks.md)

**Filter:** `name` (optional, exact).
**Returns:** list `networks` with `name`, `type`, `description`.

```hcl
data "multipass_networks" "all" {}
```

### multipass_instance (data source)

Read-only inspection of an existing instance. Full schema: [docs/data-sources/instance.md](docs/data-sources/instance.md)

**Required:** `name`.

Computed `zone` reports placement on 1.17+ and is null on older versions. During zone outages, daemon metadata remains readable and guest metrics are null with a warning.
**Returns:** `state`, `release`, `image_release`, `ipv4`, `cpu_count`, `memory_total_bytes`, `memory_used_bytes`, `disk_total_bytes`, `disk_used_bytes`, `snapshot_count`, `last_updated`.

```hcl
data "multipass_instance" "vm" {
  name = "my-vm"
}
```

### multipass_snapshots

List snapshots for an instance. Full schema: [docs/data-sources/snapshots.md](docs/data-sources/snapshots.md)

**Required:** `instance`. **Optional:** `name` (exact filter).
**Returns:** list `snapshots` with `instance`, `name`, `comment`, `parent`.

```hcl
data "multipass_snapshots" "all" {
  instance = "my-vm"
}
```

## Import Reference

| Resource                 | Import ID format              | Example                                              |
|--------------------------|-------------------------------|------------------------------------------------------|
| `multipass_instance`     | Instance name                 | `terraform import multipass_instance.dev dev-box`    |
| `multipass_alias`        | Alias name                    | `terraform import multipass_alias.shell app-shell`   |
| `multipass_snapshot`     | `<instance>.<snapshot>`       | `terraform import multipass_snapshot.b my-app.snap1` |
| `multipass_file_upload`  | `<instance>:<destination>`    | `terraform import multipass_file_upload.c vm:/path`  |
| `multipass_file_download`| Not importable                | —                                                    |

## Troubleshooting

**"Multipass version X.Y.Z is below the minimum supported version"**
Upgrade Multipass to >= 1.13. The provider requires JSON output support added in that release.

**Instance creation hangs or times out**
Set `timeouts { create = "20m" }` for large images or slow networks. Increase `command_timeout` at the provider level. If using `cloud_init`, the launch itself may be fast but cloud-init runs async — use `wait_for_cloud_init = true` if downstream resources depend on it.

**"cloud_init" vs "cloud_init_file" conflict**
These are mutually exclusive. Use `cloud_init_file` for a path to a YAML file, or `cloud_init` for inline content (e.g. from `file()` or `templatefile()`).

**Networks changes destroy the instance**
The `networks` block uses `RequiresReplace` — any change to the network list forces recreation. Plan network config before first apply.

**Snapshot fails: "instance is not stopped"**
Multipass requires instances to be stopped before snapshotting. Stop the instance first or use `depends_on` for proper sequencing.

**File upload shows no changes but remote file differs**
The provider tracks content via `content_hash` (SHA256 of the local payload). Remote in-place modifications are not detected.

**File download not re-running**
Use the `triggers` argument with a changing value (e.g. `multipass_instance.app.last_updated`) to force re-download.

**Instance "Deleted" unexpectedly**
If soft-deleted outside Terraform, set `auto_recover = true` to automatically recover. Pair with `auto_start_on_recover = true` to also start it.

## Examples

- [availability-zones/](examples/availability-zones/main.tf) — fixed zone placement (1.17+).
- [multi-distro/](examples/multi-distro/main.tf) — Debian and Fedora (1.17+).

See [`examples/`](examples/) for complete working configurations:
- `basic/` — one Ubuntu LTS instance with no host-specific configuration
- `dev-lab/` — multi-tier lab (DB/API/Web) with dependency ordering
- `bridged-workstation/` — bridged networking, host mounts, primary instance
- `cloud-init-lab/` — cloud-init from file and template
- `file-provisioner/` — upload/download workflows with triggers
