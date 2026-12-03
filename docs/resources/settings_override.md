---
page_title: "unionai_settings_override Resource - terraform-provider-unionai"
subcategory: ""
description: |-
  Manages run defaults (default queue, storage locations, service account) at one settings scope.
---

# unionai_settings_override (Resource)

Manages `default_queue`, `run_base_dir`, `raw_data_path` and `service_account` at one settings scope. These are the same settings that `flyte edit settings` and the console's settings page write.

Settings resolve from the narrowest scope outwards: project, then domain, then organization. The scope this resource writes to is implied by which of `domain` and `project` are set:

| `domain` | `project` | Scope |
| --- | --- | --- |
| unset | unset | Organization |
| set | unset | Domain |
| set | set | Project in that domain |

An attribute left unset inherits from the parent scope.

~> **This resource owns only the four attributes above.** Other settings stored at the same scope (task resource defaults, labels, annotations, environment variables and so on) are preserved on every apply. Declare at most one `unionai_settings_override` per scope: two resources on the same scope would overwrite each other's attributes.

~> **Destroying the resource clears its four attributes at that scope**, so they inherit from the parent scope again. Other settings at the scope are kept.

## Example Usage

### Default queue for the organization

```terraform
resource "unionai_queue" "batch" {
  name     = "batch"
  clusters = ["*"]
}

resource "unionai_settings_override" "org" {
  default_queue = unionai_queue.batch.name
}
```

### Per-project storage and identity

```terraform
resource "unionai_settings_override" "research" {
  domain  = "production"
  project = "research"

  run_base_dir    = "gs://research-data/meta"
  raw_data_path   = "gs://research-data/raw"
  service_account = "research-runner"
}
```

`run_base_dir` moves run metadata (inputs and outputs) and `raw_data_path` moves offloaded data such as files and dataframes. Set both to keep all of a project's run data in one place.

## Schema

### Optional

- `org` (String) Organization. Defaults to the provider's organization, and must match the organization the provider is authenticated to. Changing this forces replacement.
- `domain` (String) Domain, e.g. `development`. Omit for organization scope. Changing this forces replacement.
- `project` (String) Project name. Requires `domain`. Omit for organization or domain scope. Changing this forces replacement.
- `default_queue` (String) Default queue for task runs. The queue must exist and be active.
- `run_base_dir` (String) Base location for run metadata such as inputs and outputs, e.g. `gs://my-bucket/prefix`.
- `raw_data_path` (String) Base path for raw data storage, e.g. `gs://my-bucket/prefix`.
- `service_account` (String) Kubernetes service account for task pods.

### Read-Only

- `id` (String) Identifier: `<org>[/<domain>[/<project>]]`.
- `scope` (String) Resolved scope level: `ORG`, `DOMAIN` or `PROJECT`.

## Import

Import a scope using `<org>`, `<org>/<domain>` or `<org>/<domain>/<project>`:

```shell
terraform import unionai_settings_override.org my-org
terraform import unionai_settings_override.research my-org/production/research
```
