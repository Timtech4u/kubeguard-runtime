# KubeGuard Runtime

Production reference implementation solving two recurring multi-cluster Kubernetes & IaC engineering problems:

1. **Persistent Kubernetes Resource & Policy Overrides (`MutatingAdmissionWebhook` + `ResourcePolicy` CRD + Server-Side Apply):** Enforces CPU/memory floors, replica floors, and mandatory labels so user `kubectl apply` or GitOps syncs cannot silently overwrite critical platform guardrails — *without* clobbering developer-owned fields (container images, env vars, annotations).
2. **Multi-Environment, Multi-Cloud Terraform Promotion (`infra/`):** Directory-per-environment isolated state (`staging`, `prod`) pinning shared modules across **GCP GKE Autopilot** and **AWS EKS** with KMS envelope encryption, keyless CI authentication (**Workload Identity Federation / AWS OIDC**), and automated drift checks.

---

## Architecture

```mermaid
flowchart LR
  Dev["Developer / Argo CD\nkubectl apply"] --> APIServer["Kubernetes API Server"]
  APIServer -->|"AdmissionReview (v1)"| Webhook["KubeGuard\nMutatingAdmissionWebhook"]
  CRD["ResourcePolicy CRD\n(policy.timtech4u.dev/v1alpha1)"] --> Webhook
  Webhook -->|"RFC 6902 JSONPatch"| APIServer
  CRD --> Reconciler["KubeGuard SSA Reconciler"]
  Reconciler -->|"PATCH ?fieldManager=kubeguard-controller&force=true\n(owned override fields only)"| APIServer
```

### Why Both a Mutating Webhook *and* Server-Side Apply Field Ownership?

- **Admission-time prevention (`MutatingAdmissionWebhook`):** Intercepts `CREATE`/`UPDATE` on matching `Deployment` objects and returns an RFC 6902 `JSONPatch` before the object is persisted to `etcd`.
- **Continuous drift healing (`Server-Side Apply`):** If a policy is created *after* workloads already exist (or a webhook was temporarily bypassed), the controller issues a minimal `application/apply-patch+json` request under `fieldManager=kubeguard-controller&force=true`. Because only policy-owned keys (`spec.replicas`, container `resources`, mandatory `labels`) are included in the apply payload, Kubernetes field management preserves all user/GitOps-managed fields cleanly without reconciliation wars.

---

## Quick Verification

```bash
# Run race-enabled Go unit & mock-API integration tests
go vet ./...
go test -v -race ./...

# Verify Terraform formatting across all modules & environments
terraform fmt -check -recursive infra/
```

---

## Repository Layout

- `api/v1alpha1/` — `ResourcePolicy` CRD Go types and selector matching logic.
- `internal/webhook/` — `admission.k8s.io/v1` `MutatingAdmissionWebhook` HTTP handler, RFC 6902 JSONPatch builder, and tests.
- `internal/controller/` — Strictly scoped Kubernetes Server-Side Apply (`SSA`) drift reconciler (`fieldManager=kubeguard-controller`).
- `cmd/manager/` — Production server with TLS support, `/healthz`, `/readyz`, Prometheus `/metrics`, and graceful `SIGTERM` drain.
- `deploy/crd/` — OpenAPI v3 `CustomResourceDefinition` manifest.
- `infra/modules/` — Reusable `gke-workload-platform` (GKE Autopilot + WIF) and `eks-workload-platform` (EKS + KMS secrets encryption + IAM) Terraform modules.
- `infra/envs/` — Environment-isolated `staging` and `prod` stacks preventing cross-environment state blast radius.
- `.github/workflows/ci.yml` — Automated Go race tests + Terraform formatting/validation + scheduled weekday drift checks.
