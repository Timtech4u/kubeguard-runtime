terraform {
  required_version = ">= 1.10.0"

  # Isolated remote state per environment.
  # backend "gcs" {
  #   bucket = "kubeguard-tfstate-staging"
  #   prefix = "platform/staging"
  # }
}

variable "gcp_project_id" {
  type    = string
  default = "kubeguard-staging-example"
}

variable "aws_private_subnet_ids" {
  type    = list(string)
  default = ["subnet-00000000000000011", "subnet-00000000000000012"]
}

module "gke_staging" {
  source            = "../../modules/gke-workload-platform"
  project_id        = var.gcp_project_id
  region            = "europe-west1"
  environment       = "staging"
  cluster_name      = "kubeguard-staging-gke"
  release_channel   = "REGULAR"
  github_repository = "Timtech4u/kubeguard-runtime"
}

module "eks_staging" {
  source             = "../../modules/eks-workload-platform"
  region             = "eu-west-1"
  environment        = "staging"
  cluster_name       = "kubeguard-staging-eks"
  kubernetes_version = "1.31"
  subnet_ids         = var.aws_private_subnet_ids
  github_repository  = "Timtech4u/kubeguard-runtime"
}
