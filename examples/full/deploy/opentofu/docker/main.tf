# What atlas's Docker install runs on a host, read without managing it: the smallest root an
# operator's stack deploys from atlas's OpenTofu package.

data "stowage_docker_install" "atlas" {
  name             = "atlas"
  short_name       = "at"
  host             = var.host
  user             = var.user
  known_hosts_line = var.known_hosts_line
  work_dir         = "/srv"
}

output "atlas_version" {
  value = data.stowage_docker_install.atlas.installed.version
}
