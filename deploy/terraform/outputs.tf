output "namespace" {
  value = helm_release.dce.namespace
}

output "driver_service" {
  description = "Service of the driver's HTTP API, for the dce CLI (DCE_URL)."
  value       = "${var.release}-driver"
}

output "chart_version" {
  value = helm_release.dce.metadata.version
}
