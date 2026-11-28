terraform {
  required_version = ">= 1.10.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.70"
    }
  }
}

variable "region" {
  type        = string
  default     = "eu-west-1"
  description = "AWS region for EKS cluster."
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
  description = "EKS cluster name."
}

variable "kubernetes_version" {
  type        = string
  default     = "1.31"
  description = "Pinned EKS control plane Kubernetes version."
}

variable "subnet_ids" {
  type        = list(string)
  description = "Private subnet IDs for EKS control plane ENIs."
}

variable "github_repository" {
  type        = string
  description = "GitHub org/repo allowed to assume the CI OIDC role."
}

resource "aws_kms_key" "eks_secrets" {
  description             = "KMS key for EKS etcd secrets envelope encryption (${var.environment})"
  deletion_window_in_days = var.environment == "prod" ? 30 : 7
  enable_key_rotation     = true

  tags = {
    Environment = var.environment
    ManagedBy   = "terraform"
    Platform    = "kubeguard"
  }
}

resource "aws_iam_role" "cluster" {
  name = "${var.cluster_name}-eks-cluster-role"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "eks.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_eks_cluster" "this" {
  name     = var.cluster_name
  version  = var.kubernetes_version
  role_arn = aws_iam_role.cluster.arn

  vpc_config {
    subnet_ids              = var.subnet_ids
    endpoint_private_access = true
    endpoint_public_access  = var.environment != "prod"
  }

  encryption_config {
    provider {
      key_arn = aws_kms_key.eks_secrets.arn
    }
    resources = ["secrets"]
  }

  tags = {
    Environment = var.environment
    ManagedBy   = "terraform"
    Platform    = "kubeguard"
  }
}

output "cluster_name" {
  value = aws_eks_cluster.this.name
}

output "kms_key_arn" {
  value = aws_kms_key.eks_secrets.arn
}
