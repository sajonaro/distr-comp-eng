# DCE is one Helm chart (deploy/chart). This installs it, with your values, as a Terraform resource.
resource "helm_release" "dce" {
  name             = var.release
  namespace        = var.namespace
  create_namespace = true
  chart            = "${path.module}/../chart"

  values = [for f in var.values_files : file(f)]
  set    = [for k, v in var.set : { name = k, value = v }]
  set_sensitive = var.database_password == null || var.database_password == "" ? [] : [
    { name = "database.password", value = var.database_password },
  ]

  atomic  = true # a failed install or upgrade is rolled back, not left half-applied
  wait    = true
  timeout = 300
}
