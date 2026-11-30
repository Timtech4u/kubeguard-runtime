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
- **Continuous drift healing (`Server-Side Apply`):** If a policy is created *after* workloads already exist (or a webhook was temporarily bypassed), the controller issues a minimal `application/apply-patch+yaml` Server-Side Apply request under `fieldManager=kubeguard-controller&force=true` (with Kubernetes resource quantity canonicalization so `1000m` == `1` never triggers hot-loop patching). Because only policy-owned keys (`spec.replicas`, container `resources`, mandatory `labels`) are included in the apply payload, Kubernetes field management preserves all user/GitOps-managed fields cleanly without reconciliation wars.

---

## Verified End-to-End Against Real Kubernetes (Cloudflare Containers & `kind`)

`kubeguard-runtime` includes two turnkey real-cluster E2E harnesses:

1. **Zero-Docker Ephemeral Kubernetes Control Plane on Cloudflare Containers (`cloudflare-demo/` + `scripts/e2e-cloudflare.sh`):**
   - Boots real upstream `etcd` + `kube-apiserver` (`v1.31.4`) + `kubeguard-manager` inside a scale-to-zero Cloudflare Container (`cloudflare/debian-trixie`, `durable_object` scheduling policy) in ~7.6s.
   - Exposes both a Bearer-token HTTPS bridge (`fetch()`) for immediate `kubectl` access on Workers Paid (`*.workers.dev`) **and** a raw inbound TCP `connect(socket)` passthrough handler targeting port `6443` for native mTLS `kubectl` via Cloudflare Spectrum (`Workers (tcp)`).
2. **Local `kind` Cluster E2E (`scripts/e2e-kind.sh`):** Full cluster lifecycle test wired into `.github/workflows/ci.yml`.

### Observed Live `kubectl` Verification Output (Real `kube-apiserver` v1.31.4 on Cloudflare Containers)

```text
==> Applying NON-COMPLIANT Deployment (replicas=1, cpu=50m, memory=64Mi)...
    After v1 apply: replicas=3, req.cpu=500m, req.mem=512Mi, lim.cpu=1, cost-center=core-infra

==> Applying conflicting user update (image bump + downgrade replicas=1, cpu=25m)...
    After v2 apply: image=nginx:1.27.3-alpine, release=v2, replicas=3, req.cpu=500m

==> Retroactive Server-Side Apply (SSA) drift healing on pre-existing Deployment...
    After retroactive SSA reconcile: replicas=2, req.cpu=250m, owner=finance-eng, image=nginx:1.27-alpine

NAMESPACE    NAME                       TARGETNS     MINREPLICAS   ENFORCED   AGE
production   prod-billing-guardrails    production   2             1          8s
production   prod-checkout-guardrails   production   3             1          26s

--- ManagedFields on billing-worker ---
kubeguard-controller (Apply) -> {"f:metadata":{"f:labels":{"f:cost-center":{}}},"f:spec":{"f:replicas":{},"f:template":{"f:metadata":{"f:labels":{"f:cost-center":{}}},"f:spec":{"f:containers":{"k:{\"name\":\"app\"}":{".":{},"f:name":{},"f:resources":{"f:limits":{"f:cpu":{},"f:memory":{}},"f:requests":{"f:cpu":{},"f:memory":{}}}}}}}}}
```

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
- `internal/webhook/` — `admission.k8s.io/v1` `MutatingAdmissionWebhook` HTTP handler, deterministic RFC 6902 JSONPatch builder, and tests.
- `internal/controller/` — Strictly scoped Kubernetes Server-Side Apply (`SSA`) drift reconciler (`fieldManager=kubeguard-controller`, `application/apply-patch+yaml`).
- `internal/kubeclient/` — Zero-dependency in-cluster / custom-CA Kubernetes API client syncing `ResourcePolicy` CRDs and updating `.status`.
- `internal/quantity/` — Kubernetes CPU/memory quantity canonicalizer (`1000m` == `1`, `1024Mi` == `1Gi`).
- `internal/certs/` — Pure-Go TLS CA, API server, webhook, and RSA ServiceAccount signer generator.
- `cmd/manager/` — Production server with TLS, live CRD sync + SSA controller loop, loopback API bridge, `/healthz`, `/readyz`, `/metrics`, and graceful `SIGTERM` drain.
- `deploy/` — OpenAPI v3 `CustomResourceDefinition`, RBAC/Deployment/PDB/Webhook manifests, and sample `ResourcePolicy`.
- `cloudflare-demo/` — Cloudflare Workers + Durable Object + `cloudflare/debian-trixie` Container running real `etcd` + `kube-apiserver` + `kubeguard-runtime` (with both HTTPS `fetch()` and raw Inbound TCP `connect()` handlers).
- `scripts/` — Turnkey real-cluster E2E harnesses (`e2e-cloudflare.sh` and `e2e-kind.sh`).
- `infra/modules/` & `infra/envs/` — Reusable GKE Autopilot (WIF) and EKS (KMS/IAM) Terraform modules wired into isolated `staging` and `prod` stacks.
- `.github/workflows/ci.yml` — Automated Go race tests, Terraform validation, and `kind` E2E verification.
