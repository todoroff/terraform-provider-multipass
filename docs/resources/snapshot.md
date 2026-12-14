---
page_title: "multipass_snapshot Resource - multipass"
description: "Manage a named snapshot of a stopped Multipass instance."
---

# multipass_snapshot (Resource)

Manages a named snapshot for a Multipass instance.

> **Note:** Multipass can only take snapshots of **stopped** instances. Ensure the target instance is stopped before applying this resource, or the snapshot operation will fail.

## Example Usage

```hcl
resource "multipass_snapshot" "db_snapshot" {
  instance = "lab-db"
  name     = "pre-upgrade"
  comment  = "Snapshot before DB upgrade"
}
```

## Argument Reference

| Name       | Type   | Required | Description |
| ---------- | ------ | -------- | ----------- |
| `instance` | String | Yes      | Name of the Multipass instance to snapshot. The instance must be stopped. |
| `name`     | String | No       | Multipass generates a name on creation if omitted (for example, `snapshot1`). Omission retains the existing name on updates. Specifying a different name forces recreation. |
| `comment`  | String | No       | Optional snapshot comment. Changing forces recreation. |
| `timeouts` | Block  | No       | Per-operation timeouts (`create`, `delete`). Accepts duration strings like `"5m"` or `"1h"`. Falls back to the provider `command_timeout` when not set. |

## Attributes Reference

| Name | Description |
| ---- | ----------- |
| `id` | Canonical identifier in the form `<instance>.<snapshot>`. |

## Import

An existing snapshot can be imported by the `instance.snapshot` identifier:

```bash
terraform import multipass_snapshot.db_snapshot lab-db.pre-upgrade
```

