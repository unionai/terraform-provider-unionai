resource "unionai_queue" "batch" {
  name     = "batch"
  clusters = ["*"]
}

# Org scope: every project uses the batch queue unless a narrower scope says otherwise.
resource "unionai_settings_override" "org" {
  default_queue = unionai_queue.batch.name
}

# Project scope: one project keeps its run data in its own bucket.
resource "unionai_settings_override" "research" {
  domain  = "production"
  project = "research"

  run_base_dir    = "gs://research-data/meta"
  raw_data_path   = "gs://research-data/raw"
  service_account = "research-runner"
}
