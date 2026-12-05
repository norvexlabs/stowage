variable "host" {
  type = string
}

variable "user" {
  type = string
}

variable "known_hosts_line" {
  description = "The host's key, as a known_hosts line."
  type        = string
}

variable "registry_pull_user" {
  type = string
}

variable "registry_pull_password" {
  type      = string
  sensitive = true
}

variable "release_public_key_files" {
  type = list(string)
}
