variable "kubeconfig" {
  description = "Kubeconfig of the target cluster. Required: never falls back to your default context."
  type        = string
}

variable "kube_context" {
  description = "Context in that kubeconfig; null uses its current context."
  type        = string
  default     = null
}

variable "namespace" {
  description = "Namespace DCE is installed in (created if missing)."
  type        = string
  default     = "dce"
}

variable "release" {
  description = "Helm release name; prefixes the driver and Postgres objects."
  type        = string
  default     = "dce"
}

variable "values_files" {
  description = "Chart values files, applied in order, e.g. [\"my-cluster.local.yaml\"]. See deploy/chart/values.yaml."
  type        = list(string)
}

variable "set" {
  description = "Single values on top of the files, e.g. { \"tasks.maxPods\" = \"16\" }."
  type        = map(string)
  default     = {}
}

variable "database_password" {
  description = "Password of the bundled Postgres; keeps it out of the values files."
  type        = string
  default     = null
  sensitive   = true
}
