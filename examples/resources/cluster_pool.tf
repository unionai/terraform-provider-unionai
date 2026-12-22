resource "unionai_cluster_pool" "example" {
  name = "gpu-pool"

  object_store_uri     = "s3://my-bucket/prefix"
  secret_store_type    = "AWS_SECRETS_MANAGER"
  secret_store_locator = "123456789012:us-east-2"
  image_registry       = "123456789012.dkr.ecr.us-east-2.amazonaws.com/union"
}

# S3-compatible object store, with secrets kept in the cluster.
resource "unionai_cluster_pool" "on_prem" {
  name = "on-prem"

  object_store_uri      = "s3://union-metadata"
  object_store_endpoint = "https://minio.example.com"
  secret_store_type     = "KUBERNETES"
}

# Referencing the pool's name creates the pool before anything assigned to it.
resource "unionai_queue" "gpu_pool" {
  name              = "gpu-batch"
  cluster_pool_name = unionai_cluster_pool.example.name
  clusters          = ["*"]
}

output "cluster_pool_example" {
  value = unionai_cluster_pool.example
}
