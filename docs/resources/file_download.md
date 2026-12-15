---
page_title: "multipass_file_download Resource - multipass"
description: "Download files or directories from a Multipass instance to the host."
---

# multipass_file_download (Resource)

Copies files or directories **from** a Multipass instance back to the host using `multipass transfer`, providing a Terraform-native alternative to ad-hoc `null_resource` download provisioners.

## Example Usage

```hcl
resource "multipass_instance" "dev" {
  name = "dev-shell"
}

resource "multipass_file_download" "bootstrap_copy" {
  instance    = multipass_instance.dev.name
  source      = "/home/ubuntu/bootstrap.sh"
  destination = "${path.module}/downloads/bootstrap.sh"
  create_parents = true
}

resource "multipass_file_download" "logs" {
  instance    = multipass_instance.dev.name
  source      = "/var/log/cloud-init"
  destination = "${path.module}/downloads/cloud-init"
  recursive   = true
  overwrite   = true

  # Re-download whenever the VM's last_update changes:
  triggers = {
    instance_last_updated = multipass_instance.dev.last_updated
  }
}
```

## Argument Reference

* `instance` – (Required) Name of the Multipass instance.
* `source` – (Required) Path inside the instance to download.
* `destination` – (Required) Local filesystem path where the payload will be written. Use the full final path (for directories, this is the destination directory root).
* `recursive` – (Optional) Set to `true` when downloading directories. Defaults to `false`.
* `create_parents` – (Optional) Create missing parent directories for `destination`. Defaults to `true`.
* `overwrite` – (Optional) Whether to overwrite existing files/directories. Defaults to `true`.
* `triggers` – (Optional) Map of arbitrary values that, when changed, force the resource to re-download. This mirrors `null_resource.triggers` and is useful to tie downloads to other resource changes.
* `timeouts` – (Optional) Per-operation timeouts (`create`, `update`). Accepts duration strings like `"5m"` or `"1h"`. Falls back to the provider `command_timeout` when not set.

## Attribute Reference

* `resolved_destination` - Absolute path owned by the resource. When a file is downloaded into an existing directory, this is the path of the downloaded child file.
* `id` – Identifier in the form `<instance>:<source>-><destination>`.
* `content_hash` – SHA256 hash of the downloaded payload, useful for `triggers` or downstream outputs.

## Behavior & Notes

* Refresh checks the local download. If the source instance disappears, Terraform still tracks the downloaded file or directory and can remove it on destroy. If the local download disappears, the next apply downloads it again.
* Destroying a file download removes only the downloaded file, including when `destination` is an existing directory. Other files in that directory are preserved. A recursive download owns and removes its destination directory.
* Setting `overwrite = false` on an existing download preserves its contents, hash and resolved path. With overwrite disabled, changes to `create_parents` or `timeouts` also leave the payload in place. Switching back to `overwrite = true` downloads the payload again.
* If a protected download disappears between planning and applying an update, the update stops. Run a fresh plan to schedule a new download.
* If a file replaces a downloaded directory or a directory replaces a downloaded file, refresh and protected updates stop and preserve the replacement. Restore the original download or move the replacement aside and run a fresh plan.
* Changing `triggers` replaces the resource, even with overwrite disabled. To force a fresh download without changing configuration, use `terraform apply -replace=multipass_file_download.example`.

On Linux/macOS, downloads stage under the Terraform user's home directory so the Multipass CLI and provider share the same path, including with Snap confinement. Staging is removed after the transfer; allow space for the downloaded payload there.

On Windows, recursive downloads create a temporary archive in the guest. The provider allows up to 30 additional seconds to clean it up, even after cancellation. If the archive command never started, the provider skips cleanup to avoid starting a stopped VM. A warning identifies the guest and archive path if cleanup fails.

Recursive destinations must be dedicated output directories. The provider refuses filesystem roots, the working/home directory and their ancestors (including symlink equivalents), and directories named as or containing Git or Terraform configuration/state markers (including `.git` and `.terraform`). Protected destination names are rejected even when the directory does not yet exist. Downloaded directories are checked before installation too: payloads containing these markers at any depth are rejected, preserving any previous download. These checks also apply to destroy and older state; an unsafe destination is retained with an error. Move valuable files out and correct the resource configuration before retrying.

Directory downloads are fully staged and validated before replacing the destination. The previous directory is moved aside until installation succeeds; failed installation attempts restore it, and any failed restoration reports the retained backup path.

On POSIX hosts, new directory roots use `0755` subject to the host umask. Overwrites preserve the existing root's permission mode. Staging remains private until its contents are validated and ready for installation.

Downloaded files use owner-only `0600` permissions on POSIX hosts, including files inside directory downloads. Overwriting an existing file restricts its permissions before writing new content. Remote file modes are not preserved. Windows access remains controlled by filesystem ACLs.
