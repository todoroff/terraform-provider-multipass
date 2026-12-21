# Multipass examples

Start with the [quick start](../README.md#quick-start). Its [basic configuration](basic/main.tf) creates one Ubuntu LTS VM named `dev-box` using the default network. It needs no host paths or interface names.

**Already applied the earlier basic example?** It included a `Wi-Fi` network and a `dev-shell` alias. Applying this version to that state would replace the VM and remove the alias. Keep the original configuration if you need to preserve that VM.

For each Terraform example, work in its own directory. Run `terraform init`, review the changes with `terraform plan`, then use `terraform apply` to create the resources. For OpenTofu, use `tofu` in place of `terraform` in those commands.

## Choose a configuration

| Example | What it demonstrates | Before you apply |
| --- | --- | --- |
| [Basic](basic/main.tf) | One VM with explicit CPU, memory and disk settings. | Check that `dev-box` is free on the selected daemon. |
| [Development lab](dev-lab/main.tf) | Launch DB, API and web VMs in order, create shell aliases and output the IP addresses. | The aliases assume `/workspace` exists on the API VM and PostgreSQL is installed on the DB VM. Provision these separately. |
| [Cloud-init](cloud-init-lab/main.tf) | Configure two VMs using a [YAML file](cloud-init-lab/cloud-init.yaml) and a [template](cloud-init-lab/cloud-init.tpl). | Set the host directory and replace or remove the placeholder SSH key in the YAML file. |
| [File transfers](file-provisioner/) | Upload a script, inline configuration and an application directory, then download copies to the host. | Reserve `downloads/` for the example. Destroy removes the managed copies. |
| [Bridged workstation](bridged-workstation/main.tf) | Attach two networks, mount a workspace and set a primary instance. | Adjust both interface names and the workspace path. This changes the local CLI's primary instance. |
| [Static IP](static-ip/main.tf) | Configure an extra interface through Netplan and cloud-init. | Set the host interface, MAC address and a free IP address on your subnet. |
| [Remote hosts](remote-hosts/main.tf) | Create a VM on each of two daemons using provider aliases. | [Configure trust and authentication](../docs/guides/remote-hosts.md) and supply both daemon addresses. |
| [Availability zones](availability-zones/main.tf) | Place three VMs in a fixed set of zones. | Use [Multipass CLI and daemon 1.17+](../docs/guides/multipass-1.17.md) and choose available zone names. |
| [Multiple distributions](multi-distro/main.tf) | Launch Debian and Fedora VMs and wait for cloud-init. | Use [Multipass 1.17+](../docs/guides/multipass-1.17.md). |

The [snapshot configuration](snapshot-test/main.tf) is for schema validation. A normal apply launches a running VM, but [taking a snapshot](../docs/resources/snapshot.md) requires a stopped VM.

## Clean up

Run `terraform destroy` or `tofu destroy` from the same directory with the same CLI and daemon you used to create the resources. Check the plan before confirming. This permanently deletes the managed VMs and their data.

## Pulumi

The [TypeScript and Python examples](pulumi/) use Pulumi's Terraform bridge. Follow the [Pulumi guide](../docs/guides/pulumi.md) for SDK generation, previews, deployment and cleanup.
