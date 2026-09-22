# Every integration type this Spike deployment supports. Use a type's slug as
# spike_integration.slug.
data "spike_integration_types" "all" {}

output "integration_type_slugs" {
  value = data.spike_integration_types.all.types[*].slug
}

# Setup guide for one type, e.g. to link from a runbook.
output "prometheus_setup_guide" {
  value = one([
    for integration_type in data.spike_integration_types.all.types :
    integration_type.docs_url if integration_type.slug == "prometheus"
  ])
}
