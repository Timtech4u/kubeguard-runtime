terraform {
  required_version = ">= 1.10.0"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.0"
    }
  }
}

variable "project_id" {
  type        = string
  description = "GCP project hosting the GKE Autopilot workload cluster."
}

variable "region" {
  type        = string
  default     = "europe-west1"
  description = "GCP region for cluster and Cloud Router/NAT."
}

variable "environment" {
  type        = string
  description = "Deployment environment (dev, staging, prod)."
  validation {
    condition     = contains(["dev", "staging", "prod"], var.environment)
    error_message = "environment must be one of dev, staging, prod."
  }
}

variable "cluster_name" {
  type        = string
  description = "GKE Autopilot cluster name."
}

variable "release_channel" {
  type        = string
  default     = "REGULAR"
  description = "GKE release channel (RAPID for dev, REGULAR for staging/prod)."
}

variable "github_repository" {
  type        = string
  description = "GitHub org/repo authorized for keyless Workload Identity Federation CI deploys."
}

resource "google_container_cluster" "autopilot" {
  name             = var.cluster_name
  project          = var.project_id
  location         = var.region
  enable_autopilot = true

  release_channel {
    channel = var.release_channel
  }

  workload_identity_config {
    workload_pool = "${var.project_id}.svc.id.goog"
  }

  deletion_protection = var.environment == "prod"

  resource_labels = {
    environment = var.environment
    managed_by  = "terraform"
    platform    = "kubeguard"
  }
}

resource "google_service_account" "ci_deployer" {
  project      = var.project_id
  account_id   = "kubeguard-ci-${var.environment}"
  display_name = "KubeGuard CI Deployer (${var.environment})"
}

output "cluster_name" {
  value = google_container_cluster.autopilot.name
}

output "ci_service_account_email" {
  value = google_service_account.ci_deployer.email
}
