---
page_title: "multipass_file_upload Resource - multipass"
description: "Upload local files, directories, or inline content to a Multipass instance."
---

# multipass_file_upload (Resource)

Transfers local files, inline content, or entire directories into a Multipass instance—mirroring Terraform's built-in [`file` provisioner](https://developer.hashicorp.com/terraform/language/provisioners)—by shelling out to `multipass transfer`.

## Example Usage

```hcl
resource "multipass_instance" "dev" {
  name = "dev-shell"
}

resource "multipass_file_upload" "bootstrap" {
  instance    = multipass_instance.dev.name
  destination = "/home/ubuntu/bootstrap.sh"
  source      = "${path.module}/files/bootstrap.sh"

  # optional knobs mirroring `multipass transfer`
  recursive      = false
  create_parents = true
}

resource "multipass_file_upload" "cloud_cfg" {
  instance    = multipass_instance.dev.name
  destination = "/home/ubuntu/cloud.cfg"
  content     = file("${path.module}/templates/cloud.cfg.tmpl")
}
```

To upload an entire directory, enable recursion:

```hcl
resource "multipass_file_upload" "app_bundle" {
  instance    = multipass_instance.dev.name
  destination = "/opt/app"
  source      = "${path.module}/dist"
  recursive   = true
}
```

## Argument Reference

* `instance` – (Required) Name of the target Multipass instance.
* `destination` – (Required) Absolute or relative path inside the instance where the payload is placed.
* `source` – (Optional) Local file or directory to upload. Conflicts with `content`.
* `content` – (Optional) Inline data to upload. Conflicts with `source`.
* `recursive` – (Optional) Whether to copy directories recursively. Defaults to `false`. Must be `true` when `source` points to a directory.
* `create_parents` – (Optional) Whether to create parent directories automatically (`multipass transfer --parents`). Defaults to `true`.

Exactly one of `source` or `content` must be provided.

* `timeouts` – (Optional) Per-operation timeouts (`create`, `update`). Accepts duration strings like `"5m"` or `"1h"`. Falls back to the provider `command_timeout` when not set.

## Attribute Reference

* `id` – Canonical identifier of the form `<instance>:<destination>`.
* `content_hash` – SHA256 hash of the payload used for drift detection.
* `resolved_destination` – Exact remote path owned by the resource, including the child filename when uploading into an existing directory. New directory uploads and imports record an absolute guest path. Older uploads and imports may have an unset or ambiguous relative path, as described below.
* `directory` – Whether the payload is a directory. Older state can identify a file even when its exact guest path is unknown.

## Behavior & Notes

* Creating or updating an upload can start a stopped instance. The upload continues in the same apply once the guest is ready. Refresh defers guest path checks while the instance is stopped.
* Updates re-run `multipass transfer` whenever `content_hash` changes, mirroring how Terraform provisioners behave during apply.
* Inline `content` is sent through stdin. When targeting an existing directory, Multipass names this file `stream_output.dat`.
* When uploading into an existing directory, the provider preserves guest paths that include symlinks and `..`. It skips redundant parent creation because Multipass can reject symlink components during that step.
* Directory uploads can own a child of the guest's working directory, but never the working directory itself or any of its ancestors. The provider uses `realpath -m` in the guest to check the final directory, including paths recorded in state. If the check fails, the provider stops before writing or deleting files.
* Destroy removes only `resolved_destination`. File payloads use nonrecursive deletion; directory payloads own their complete directory tree. Deletion failures retain the resource in Terraform state. Legacy recursive uploads with unknown ownership retain their remote files with a warning.
* Updates keep writing to the recorded path, even if the local source filename changes. Changing between a file and a directory requires explicit resource replacement. Existing directory uploads use private guest staging to merge contents into the same owned root.
* Guest staging cleanup gets up to 30 additional seconds after an upload finishes, fails, or is canceled. Cleanup failures report the retained staging path without hiding the original transfer error.

Directory hashes include entry boundaries and types. For unchanged legacy recursive uploads, refresh upgrades the stored hash without transferring files. Changed local payloads still produce an update plan.

### Replacing a VM with the same name

When the guest is running, refresh checks the recorded `resolved_destination`. If that file, directory, or the VM itself is missing, the provider clears `content_hash` and plans an in-place transfer to the recorded path. For example, if you originally uploaded `old.conf` into `/shared` and later renamed the local source to `new.conf`, the provider restores `/shared/old.conf` and leaves `/shared/new.conf` alone. A type mismatch or failed inspection reports an error and preserves the existing ownership record. The hash covers the local payload, so refresh cannot detect remote edits or missing files inside an existing directory.

Restoration requires the recorded path to remain absent. If the replacement image or another process has created a file or directory there, the update stops before writing. Inspect the guest and move the conflicting path aside or choose a different destination. While restoration is pending, you can destroy the resource or change its destination without disturbing the new contents, even if a directory replaced a file or vice versa.

The provider stages a restoration in a private directory beside the destination. An interrupted transfer leaves the final path free for retry. The final install refuses to overwrite anything created during the transfer. Restoring a file requires `ln -T` and hard link support on the guest filesystem. Restoring a directory requires guest Python 3 with `ctypes` and Linux `renameat2` with `RENAME_NOREPLACE`. If the guest cannot perform the required operation, the update fails and leaves the destination alone.

Refresh runs before Terraform replaces the VM. To repeat an upload in the same apply even when the VM name stays the same, add a [`replace_triggered_by`](https://developer.hashicorp.com/terraform/language/meta-arguments/lifecycle#replace_triggered_by) rule to the upload:

```hcl
resource "multipass_file_upload" "config" {
  instance    = multipass_instance.dev.name
  destination = "/home/ubuntu/app.conf"
  source      = "${path.module}/files/app.conf"

  lifecycle {
    replace_triggered_by = [multipass_instance.dev]
  }
}
```

Referencing the whole VM also replaces the upload for in-place VM updates. Use a specific attribute such as `multipass_instance.dev.image` to trigger replacement only when that attribute changes.

### Upgrading existing upload state

Refresh checks the guest only when the instance is running. For older file uploads and imports with incomplete ownership information, refresh preserves the existing state and warns if the check must wait. If an update happens first, it resolves the previous upload using the source name in state. This preserves the original guest filename even if you changed the local source or switched to inline content.

An absolute path imported before version 2.2 identifies the exact file or directory. For example, an import of `vm:/srv/app` keeps `/srv/app` as its root when the first update merges a local directory into it. If versions 2.2.0 through 2.3.1 recorded `/srv/app/stream_output.dat` during refresh, the provider restores the imported root automatically. This correction applies only to imports that have never transferred a payload. Destroy removes the entire imported directory.

**Files without a recorded path.** Before version 2.2, a transfer of `old.conf` to `/shared` could write either `/shared` or `/shared/old.conf`. If the destination or VM disappears before the provider identifies the file, refresh warns and keeps the original hash. Updates stop while the path is uncertain. Destroy leaves unverified files in place.

If `/shared` was a directory, recreate it and refresh again. The provider can then restore the missing child using the original filename, or `stream_output.dat` for inline content. A file that appears at either location after the loss remains unowned. If `/shared` was the file itself, check for conflicting files before explicitly replacing the upload.

**Relative imports and recorded relative directories.** Older versions could inspect an import or merge a directory in a mounted working directory and record only a relative path. An import that has never transferred a payload could therefore refer to a different file than the one under the guest home. Ordinary file transfers already used the guest home and keep their recorded paths.

For ambiguous paths, refresh warns and destroy retains both locations. If an update finds the guest-home path missing, it writes there and records the absolute path. If that path already exists, the update stops before writing. Inspect both locations, then choose an explicit absolute `destination` or move the conflicting file or directory aside. Changing `destination` replaces the upload resource.

New relative imports resolve from the guest's default working directory. If the guest is stopped, refresh defers this check until the guest is running or an update resolves the path.

If an update cannot find an imported path before its type has been determined, it stops without writing. Restore the original path and refresh, or refresh with the guest running to remove the missing import from state and review the new upload plan.

**Directories without a recorded path.**

Older recursive uploads did not record whether `destination` was an existing parent or the newly created payload root. Refresh preserves these resources and warns that ownership is unknown. Destroy removes their Terraform record and retains the remote files with a warning.

The next successful update follows the previous Multipass transfer behavior and records its exact output path. In particular, an existing directory destination receives a child named after the local source directory. If the first upload originally created the destination itself, an update can therefore create a nested directory, just as with the previous provider. Earlier files outside the newly recorded path are retained. Subsequent updates use the recorded path, and destroy removes only that path. Review the plan and inspect retained files before cleaning them up manually.
