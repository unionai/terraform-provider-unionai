---
page_title: "unionai_cluster_pool Resource - terraform-provider-unionai"
subcategory: ""
description: |-
  Manages a Union.ai cluster pool.
---

# unionai_cluster_pool (Resource)

Manages a cluster pool: the object store, secret store and image registry configuration shared by its member clusters. Clusters and queues are assigned to a pool by name, and the pool must exist first. The resource does the same thing as `flyte create cluster-pool <name>`, without an interactive login.

Membership is not set here. A cluster chooses its pool when it is registered.

### The `default` pool

`default` is the pool clusters and queues use when they name none. Whether you need to create it depends on the organization:

- Organizations created through sign-up do not start with one. Create it, as `name = "default"`, before registering a cluster in it.
- In other organizations the control plane creates it, without any configuration, when the first cluster is registered. Import it to manage its configuration.

In an organization created through sign-up, creating the first pool also creates the organization's `default` queue in that pool. Terraform does not track that queue, and it blocks destroying the pool (see [Destroy](#destroy)).

### Match what the dataplane reports

Each dataplane reports the object store, secret store and image registry it is configured with, and the control plane compares them with the pool's values as exact strings. A cluster that differs is flagged as not matching its pool. This includes `secret_store_locator`: leaving it out does not skip the comparison.

| `secret_store_type` | Locator the dataplane reports |
| --- | --- |
| `AWS_SECRETS_MANAGER` | `<account id>:<region>` |
| `GCP_SECRET_MANAGER` | Project |
| `AZURE_KEY_VAULT` | Vault URI |
| `KUBERNETES` | None; omit `secret_store_locator` |

Changing the pool does not reconfigure its clusters. Update each dataplane to match.

### Existing pools

Terraform does not adopt a pool that already exists. If the name is taken, the apply fails with *Cluster pool already exists*. Import the pool instead (see [Import](#import)).

### Destroy

~> **Destroying a pool soft-deletes it.** The name stays reserved. Applying the same configuration again fails with *Cluster pool already exists* until the pool is restored with `flyte undelete cluster-pool <name>` and imported. Changing `name` or `org` replaces the pool, which soft-deletes the old one.

| Situation | Outcome |
| --- | --- |
| No live cluster or queue is assigned to the pool | Terraform deletes the pool, removes state, and warns that it was soft-deleted |
| Everything left in the pool is already `deleting` | Terraform waits up to 15 minutes for it to finish, then deletes the pool |
| Anything else is in the pool, such as an active cluster or a drained queue | Destroy fails at once, names what is in the way, and the resource stays in state |
| Pool is already deleted or missing | Terraform removes state |

Waiting means a pool and its clusters can be destroyed together. If the wait times out or is interrupted, the resource stays in state and the error names what is still in the pool. Run destroy again to continue. The timeout is not configurable.

The organization's `default` queue also counts if it is in the pool, and Terraform does not delete it for you: drain and delete it first.

To tell what is in the pool, the API key must be able to view the organization's clusters and queues. If it cannot, destroy fails instead of waiting.

## Example Usage

```terraform
resource "unionai_cluster_pool" "example" {
  name = "gpu-pool"

  object_store_uri     = "s3://my-bucket/prefix"
  secret_store_type    = "AWS_SECRETS_MANAGER"
  secret_store_locator = "123456789012:us-east-2"
  image_registry       = "123456789012.dkr.ecr.us-east-2.amazonaws.com/union"
}
```

### S3-compatible object store

```terraform
resource "unionai_cluster_pool" "on_prem" {
  name = "on-prem"

  object_store_uri      = "s3://union-metadata"
  object_store_endpoint = "https://minio.example.com"
  secret_store_type     = "KUBERNETES"
}
```

### Queue in the pool

Referencing the pool's name creates the pool before anything assigned to it.

```terraform
resource "unionai_queue" "gpu_pool" {
  name              = "gpu-batch"
  cluster_pool_name = unionai_cluster_pool.example.name
  clusters          = ["*"]
}
```

## Schema

### Required

- `name` (String) Pool name, unique within the organization. Should be a DNS label: at most 63 lowercase letters, digits and hyphens. Changing this forces replacement.
- `object_store_uri` (String) Object store URI, including any prefix, e.g. `s3://my-bucket/prefix`.
- `secret_store_type` (String) Secret store type. One of `AWS_SECRETS_MANAGER`, `GCP_SECRET_MANAGER`, `AZURE_KEY_VAULT`, `KUBERNETES`, `VAULT`, `OCI_VAULT`.

### Optional

- `org` (String) Organization that owns the pool. Defaults to the provider's organization. Must be the organization the API key acts in; anything else is an error. Changing this forces replacement.
- `object_store_endpoint` (String) Endpoint override for S3-compatible object stores. Omit it for a cloud provider's own object store.
- `secret_store_locator` (String) Identifies the secret store among others of its type. See the table above.
- `image_registry` (String) Image registry repository (host and path) the pool's clusters push to and pull from. If omitted, the control plane fills it in from the first member cluster that reports one, and Terraform keeps that value. Removing it from the configuration does not clear it.

### Read-Only

- `id` (String) Identifier in the form `org/name`.

## Import

Pools can be imported by name, in the provider's organization, or as `org/name`:

```shell
terraform import unionai_cluster_pool.example gpu-pool
terraform import unionai_cluster_pool.example acme/gpu-pool
```

This is also the way to adopt a pool created with `flyte create cluster-pool`. Soft-deleted pools cannot be imported until they are restored.
