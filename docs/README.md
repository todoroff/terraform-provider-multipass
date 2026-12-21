# Multipass Terraform Provider

Follow the [quick start](../README.md#quick-start) to launch a VM using Terraform or OpenTofu. The provider runs the Multipass CLI on the same machine as your infrastructure tool.

## Configuration

See the [provider configuration reference](index.md) for CLI discovery, timeouts, image defaults and daemon selection. For Pulumi, see the [Terraform bridge guide](guides/pulumi.md) and [TypeScript and Python examples](../examples/pulumi/).

Use `server_address = "host:50051"` to select a remote daemon. The [remote-host guide](guides/remote-hosts.md) covers authentication, multiple provider aliases, and network requirements. Omitting the address preserves `MULTIPASS_SERVER_ADDRESS` and the CLI's local default behavior.

## Resources

- [`multipass_instance`](resources/instance.md) – manage VM lifecycle, networks, mounts, and metadata.
- [`multipass_alias`](resources/alias.md) – expose commands from instances as host aliases.
- [`multipass_snapshot`](resources/snapshot.md) – manage named snapshots for stopped instances.
- [`multipass_file_upload`](resources/file_upload.md) – upload files, directories, or inline content.
- [`multipass_file_download`](resources/file_download.md) – download files or directories to the host.

## Data Sources

- [`multipass_zones`](data-sources/zones.md) – list availability zones, availability, and subnets (CLI and daemon >= 1.17).
- [`multipass_images`](data-sources/images.md) – enumerate launchable images/blueprints.
- [`multipass_networks`](data-sources/networks.md) – list host bridge targets.
- [`multipass_instance`](data-sources/instance.md) – inspect existing Multipass instances.
- [`multipass_snapshots`](data-sources/snapshots.md) – list snapshots for an instance.

## Examples

See the [1.17 guide](guides/multipass-1.17.md), [zone example](../examples/availability-zones/main.tf), and [Debian/Fedora example](../examples/multi-distro/main.tf).

Browse [all examples and their setup requirements](../examples/README.md). For local builds, tests and documentation checks, see [Contributing](../CONTRIBUTING.md).
