terraform {
  required_version = ">= 1.10.0"

  # Isolated remote state per environment — never share state across dev/staging/prod.
  # backend "gcs" {
  #   bucket = "kubeguard-tfstate-prod"
  #   prefix = "platform/prod"
  # }
}

variable "gcp_project_id" {
  type    = string
  default = "kubeguard-prod-example"
}

variable "aws_private_subnet_ids" {
  type    = list(string)
  default = ["subnet-00000000000000001", "subnet-00000000000000002"]
}

module "gke_prod" {
  source            = "../../modules/gke-workload-platform"
  project_id        = var.gcp_project_id
  region            = "europe-west1"
  environment       = "prod"
  cluster_name      = "kubeguard-prod-gke"
  release_channel   = "REGULAR"
  github_repository = "Timtech4u/kubeguard-runtime"
}

module "eks_prod" {
  source             = "../../modules/eks-workload-platform"
  region             = "eu-west-1"
  environment        = "prod"
  cluster_name       = "kubeguard-prod-eks"
  kubernetes_version = "1.31"
  subnet_ids         = var.aws_private_subnet_ids
  github_repository  = "Timtech4u/kubeguard-runtime"
}
