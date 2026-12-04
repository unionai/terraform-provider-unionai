data "unionai_node_groups" "example" {
  cluster = "prod-us-east-2"
}

output "node_groups_prod" {
  value = data.unionai_node_groups.example
}

output "prod_accelerator_partition_strategies" {
  value = {
    for group in data.unionai_node_groups.example.node_group : group.name => [
      for accelerator in group.accelerator : accelerator.partition_strategy
    ]
  }
}
