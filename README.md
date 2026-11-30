# KubeGuard Runtime

Production reference implementation solving two recurring multi-cluster Kubernetes and IaC engineering problems:

1. **Persistent Kubernetes Resource & Policy Guardrails (`MutatingAdmissionWebhook` + `ValidatingAdmissionWebhook` + `ResourcePolicy` CRD + Server-Side Apply):** Enforces CPU/memory floors, replica floors, mandatory labels, and security guardrails (blocking privileged containers and `:latest` tags) so user `kubectl apply` or GitOps syncs cannot silently overwrite critical platform settings, without clobbering developer-owned fields (container images, env vars, annotations).
2. **Multi-Environment, Multi-Cloud Terraform Promotion (`infra/`):** Directory-per-environment isolated state (`staging`, `prod`) pinning shared modules across **GCP GKE Autopilot** and **AWS EKS** with KMS envelope encryption, keyless CI authentication (**Workload Identity Federation / AWS OIDC**), and automated drift checks.

---

## Architecture

```mermaid
flowchart LR
  Dev["Developer / Argo CD\nkubectl apply"] --> APIServer["Kubernetes API Server"]
  APIServer -->|"AdmissionReview (v1)"| Webhook["KubeGuard\nMutating & Validating Webhooks"]
  CRD["ResourcePolicy CRD\n(policy.timtech4u.dev/v1alpha1)"] --> Webhook
  Webhook -->|"RFC 6902 JSONPatch / Allow-Deny"| APIServer
  CRD --> Reconciler["KubeGuard SSA Reconciler"]
  Reconciler -->|"PATCH ?fieldManager=kubeguard-controller&force=true\n(owned override fields only)"| APIServer
```

### Why Both Admission Webhooks *and* Server-Side Apply Field Ownership?

- **Admission-time prevention (`MutatingAdmissionWebhook` & `ValidatingAdmissionWebhook`):** Intercepts `CREATE` and `UPDATE` requests on matching `Deployment` objects. `/mutate` injects persistent overrides via RFC 6902 `JSONPatch`, while `/validate` rejects privileged containers and unpinned `:latest` images before anything reaches `etcd`.
- **Continuous drift healing (`Server-Side Apply`):** If a policy is created *after* workloads already exist (or a webhook was temporarily bypassed), the controller issues a minimal `application/apply-patch+yaml` Server-Side Apply request under `fieldManager=kubeguard-controller&force=true` (with Kubernetes resource quantity canonicalization so `1000m` == `1` never triggers hot-loop patching). Because only policy-owned keys (`spec.replicas`, container `resources`, mandatory `labels`) are included in the apply payload, Kubernetes field management preserves all user and GitOps-managed fields cleanly without reconciliation wars.

---

## Verified End-to-End Against Real Kubernetes (Cloudflare Containers & `kind`)

`kubeguard-runtime` includes two turnkey real-cluster E2E harnesses:

1. **Zero-Docker Persistent Kubernetes Control Plane on Cloudflare Containers (`cloudflare-demo/` + `scripts/e2e-cloudflare.sh`):**
   - Boots real upstream `etcd` (`v3.5.17`), `kube-apiserver` (`v1.32.2`), `kube-controller-manager`, `kube-scheduler`, `kwok` virtual edge nodes, and `kubeguard-manager` inside a scale-to-zero Cloudflare Container (`cloudflare/debian-trixie`, `durable_object` scheduling policy).
   - Persists `etcd` state across full container destruction via Cloudflare Container Snapshots stored in Durable Object SQLite, with transparent auto-wake on the next `kubectl` call.
   - Exposes both a two-tier Bearer-token HTTPS bridge (`fetch()`, admin vs. scoped `developer` RBAC) for immediate `kubectl` access on Workers Paid (`*.workers.dev`) **and** a raw inbound TCP `connect(socket)` passthrough handler targeting port `6443` for native mTLS `kubectl` via Cloudflare Spectrum (`Workers (tcp)`).
2. **Local `kind` Cluster E2E (`scripts/e2e-kind.sh`):** Full cluster lifecycle test wired into `.github/workflows/ci.yml`.

### Observed Live `kubectl` Verification Output (Real `kube-apiserver` v1.32.2 on Cloudflare Containers)

```text
==> Scoped RBAC check (developer user):
    Error from server (Forbidden): resourcepolicies.policy.timtech4u.dev "prod-checkout-guardrails" is forbidden

==> ValidatingAdmissionWebhook check (:latest image in production):
    admission webhook "validate.policy.timtech4u.dev" denied the request:
    kubeguard policy requires a pinned image tag or digest for container "app" (refusing "nginx:latest")

==> Applying NON-COMPLIANT Deployment (replicas=1, cpu=50m, memory=64Mi)...
    After v1 apply: replicas=3, req.cpu=500m, lim.cpu=1, runningPods=3

==> Applying conflicting user update (image bump + downgrade replicas=1, cpu=25m)...
    After v2 apply: image=nginx:1.27.3-alpine, release=v2, replicas=3, req.cpu=500m

==> Checkpoint -> Destroy Container (0 live instances) -> Plain kubectl Auto-Wake:
NAME                   STATUS   ROLES   AGE   VERSION
node/cf-edge-node-01   Ready    agent   10m   v1.32.2-kwok
node/cf-edge-node-02   Ready    agent   10m   v1.32.2-kwok

NAME                                                           TARGETNS     MINREPLICAS   ENFORCED
resourcepolicy.policy.timtech4u.dev/prod-billing-guardrails    production   2             1
resourcepolicy.policy.timtech4u.dev/prod-checkout-guardrails   production   3             1

NAME                             READY   UP-TO-DATE   AVAILABLE   IMAGES
deployment.apps/billing-worker   2/2     2            2           nginx:1.27-alpine
deployment.apps/checkout-api     3/3     3            3           nginx:1.27.3-alpine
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

- `api/v1alpha1/`: `ResourcePolicy` CRD Go types and selector matching logic.
- `internal/webhook/`: `admission.k8s.io/v1` `MutatingAdmissionWebhook` (`/mutate`) and `ValidatingAdmissionWebhook` (`/validate`) handlers, deterministic RFC 6902 JSONPatch builder, and tests.
- `internal/controller/`: Strictly scoped Kubernetes Server-Side Apply (`SSA`) drift reconciler (`fieldManager=kubeguard-controller`, `application/apply-patch+yaml`).
- `internal/kubeclient/`: Zero-dependency in-cluster and custom-CA Kubernetes API client syncing `ResourcePolicy` CRDs and updating `.status`.
- `internal/quantity/`: Kubernetes CPU/memory quantity canonicalizer (`1000m` == `1`, `1024Mi` == `1Gi`).
- `internal/certs/`: Pure-Go TLS CA, API server, webhook, and RSA ServiceAccount signer generator.
- `cmd/manager/`: Production server with TLS, live CRD sync + SSA controller loop, loopback API bridge, `/healthz`, `/readyz`, `/metrics`, and graceful `SIGTERM` drain.
- `deploy/`: OpenAPI v3 `CustomResourceDefinition`, RBAC/Deployment/PDB/Webhook manifests, and sample `ResourcePolicy`.
- `cloudflare-demo/`: Cloudflare Workers + Durable Object + `cloudflare/debian-trixie` Container running real `etcd`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kwok`, and `kubeguard-runtime` (with HTTPS `fetch()`, Durable Object snapshot persistence, auto-wake, and raw Inbound TCP `connect()` handlers).
- `scripts/`: Turnkey real-cluster E2E harnesses (`e2e-cloudflare.sh` and `e2e-kind.sh`).
- `infra/modules/` & `infra/envs/`: Reusable GKE Autopilot (WIF) and EKS (KMS/IAM) Terraform modules wired into isolated `staging` and `prod` stacks.
- `.github/workflows/ci.yml`: Automated Go race tests, Terraform validation, and `kind` E2E verification.
