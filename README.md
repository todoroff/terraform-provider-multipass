# Terraform Provider for Multipass

[![Latest release](https://img.shields.io/github/v/release/todoroff/terraform-provider-multipass)](https://github.com/todoroff/terraform-provider-multipass/releases/latest)
[![CI on master](https://github.com/todoroff/terraform-provider-multipass/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/todoroff/terraform-provider-multipass/actions/workflows/ci.yml)
[![MIT license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

<p align="center">
  <img width="600" src="assets/terraform-provider-multipass-header-editorial.png" alt="Terraform and Multipass managing three virtual machines" />
</p>

Manage local and remote Multipass VMs with **Terraform** or **OpenTofu**. Start with one Ubuntu VM, then build a three-VM lab, configure guests with cloud-init, or transfer files without provisioners.

[Terraform Registry](https://registry.terraform.io/providers/todoroff/multipass/latest/docs) · [OpenTofu Registry](https://search.opentofu.org/provider/todoroff/multipass/latest) · [Provider docs](docs/index.md) · [Examples](examples/) · [Pulumi](docs/guides/pulumi.md)

## Quick start

Install [Multipass](https://documentation.ubuntu.com/multipass/latest/how-to-guides/install-multipass/) (1.13+) and either [Terraform](https://developer.hashicorp.com/terraform/install) (1.6+) or [OpenTofu](https://opentofu.org/docs/intro/install/). The provider runs the `multipass` CLI on the machine where you run Terraform or OpenTofu.

Run `multipass version` to check that the CLI and daemon respond. If `MULTIPASS_SERVER_ADDRESS` is set, the example uses that daemon. Check `multipass list` for an existing `dev-box`. If the name is taken, choose a different name in both the configuration and the shell command.

### Create a VM

Save this [example](examples/basic/main.tf) as `main.tf` in an empty directory.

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
  memory = "2G"
  disk   = "10G"
}
```

Run these commands in that directory. **For OpenTofu**, keep `main.tf` unchanged and use `tofu` instead of `terraform` in all shell commands below.

```sh
terraform init
terraform apply
```

Review the plan before approving. Expect **1 to add, 0 to change, 0 to destroy**. The first launch may take a few minutes while Multipass downloads the Ubuntu LTS image.

### Connect

After `terraform apply` succeeds, open a shell in the VM.

```sh
multipass shell dev-box
```

Type `exit` to return to your host. To try an in-place resize, change `memory` to `"4G"` and run `terraform apply` again. Multipass stops the running VM, resizes it, then starts it again.

### Clean up

Use the same directory, CLI and Multipass daemon you used to create the VM. Review the plan before confirming. **This permanently deletes the VM and its data.**

```sh
terraform destroy
```

## Examples

| Task | Start here |
| --- | --- |
| Create database, API and web VMs in order and output their IP addresses | [Three-VM lab](examples/dev-lab/main.tf) |
| Provision a builder and a runner from a YAML file and a template | [Cloud-init](examples/cloud-init-lab/) |
| Share a host directory and attach extra network interfaces | [Bridged workstation](examples/bridged-workstation/main.tf) |
| Upload a script, inline configuration and a directory, then download the results | [File transfers](examples/file-provisioner/) |
| Create a VM on each of two remote hosts | [Remote hosts](examples/remote-hosts/main.tf) |
| Choose availability zones or launch Debian and Fedora on Multipass 1.17+ | [Zone placement](examples/availability-zones/main.tf) · [Multiple distributions](examples/multi-distro/main.tf) |

See [all examples and their setup requirements](examples/README.md) before applying configurations that use host paths, network interfaces or remote daemons.

## Provider configuration

The [provider](docs/index.md) works with an empty `provider "multipass" {}` block. All four settings are optional.

| Setting | Default | Purpose |
| --- | --- | --- |
| `multipass_path` | `multipass` on `PATH` | Select a specific CLI executable. |
| `server_address` | `MULTIPASS_SERVER_ADDRESS`, then the local daemon | Select the daemon for this provider configuration. |
| `command_timeout` | `600` seconds | Set a positive timeout for CLI commands. |
| `default_image` | `lts` | Choose the image for instances that omit `image`. |

For **remote hosts**, establish TLS trust and authenticate the local CLI user with each daemon first. Use a provider alias and `server_address` for each host. The [remote-host guide](docs/guides/remote-hosts.md) covers SSH tunnels, guest connectivity and mount paths.

## Resources

| Resource | What it manages |
| --- | --- |
| [`multipass_instance`](docs/resources/instance.md) | A VM, including sizing, cloud-init, networks, mounts and zone placement. |
| [`multipass_alias`](docs/resources/alias.md) | A host shortcut that runs a command inside a VM. |
| [`multipass_snapshot`](docs/resources/snapshot.md) | A named snapshot. Stop the VM before taking one. |
| [`multipass_file_upload`](docs/resources/file_upload.md) | A file, directory or inline content copied into a VM. |
| [`multipass_file_download`](docs/resources/file_download.md) | A file or directory copied from a VM to the host. |

### What happens to your data

- **Resizing** keeps the VM by default. Changing CPU or memory allocations or growing the disk restarts a running VM. A stopped VM stays stopped. Removing a size setting keeps its allocation. [In-place resizing](docs/resources/instance.md#resizing) cannot shrink the disk.
- **Replacement** deletes the old VM and its data. Changes to the name, image, cloud-init or networks require replacement, as does choosing a different zone. Set `resize_policy = "replace"` to rebuild on size changes too.
- **File transfers** use the recorded path for cleanup. Destroy removes the managed file or directory tree. Use dedicated directories for recursive uploads and downloads.

## Data sources

| Data source | What it returns |
| --- | --- |
| [`multipass_instance`](docs/data-sources/instance.md) | State, addresses and resource usage for an existing VM. |
| [`multipass_images`](docs/data-sources/images.md) | Launchable images filtered by name, alias, kind or search text. |
| [`multipass_networks`](docs/data-sources/networks.md) | Host interfaces available for bridged networking. |
| [`multipass_snapshots`](docs/data-sources/snapshots.md) | Snapshots of a VM, optionally filtered by name. |
| [`multipass_zones`](docs/data-sources/zones.md) | Zone names, availability and subnets. Requires [Multipass CLI and daemon 1.17+](docs/guides/multipass-1.17.md). |

## Pulumi

Use the [Pulumi guide](docs/guides/pulumi.md) to generate an SDK through Pulumi's Terraform bridge. The [TypeScript](examples/pulumi/typescript/) and [Python](examples/pulumi/python/) examples create a VM, add a shell alias and upload a greeting containing the VM's IP addresses.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) to build the provider, run tests and validate documentation.

## License

[MIT](LICENSE)
