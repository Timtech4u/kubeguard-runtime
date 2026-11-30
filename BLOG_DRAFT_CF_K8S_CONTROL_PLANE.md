# I Ran a Persistent, Scale-to-Zero Kubernetes 1.32 Control Plane Inside a $5 Cloudflare Container (With Webhooks, RBAC & Auto-Wake)

*How I booted upstream `etcd`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kwok` virtual edge nodes, and both Mutating & Validating Admission Controllers on Cloudflare Containers — persisted state across full container destruction with Durable Object Snapshots, and learned exactly where this architecture shines (and where it stops).*

---

Every Kubernetes engineer has hit the same wall: you write a Go Admission Controller, a custom CRD, or a Server-Side Apply reconciler, your unit tests pass against mock HTTP servers, and now you need a **real** Kubernetes API server to verify it won't explode in production.

Normally, that means installing Docker and `kind` locally (burning laptop RAM), or spinning up a GKE/EKS cluster that bills while idle.

I wanted to push Cloudflare's new **Cloudflare Containers** + **Durable Objects** primitives as far as they could go on the standard **$5/month Workers Paid plan** — with **zero local Docker**, **real persistent state across scale-to-zero**, **scoped RBAC**, **both Mutating and Validating Admission Controllers**, and **real Pod scheduling**.

The result surprised even me: I destroyed the container completely (0 live instances running), waited three seconds, ran plain `kubectl get nodes,rpol,deploy,pods -n production` from my laptop — and the Durable Object **automatically woke a brand-new container from a 138 MB snapshot** and handed back all my CRDs, Deployments, and Running Pods intact.

Here is the plain-English breakdown of how it works, the real production bug it caught immediately, why we chose upstream binaries + `kwok` over `k3s`, and an honest security & workload verdict.

---

## First: What This Actually Is (and What It Isn't)

Before anything else, let's be 100% honest about what runs inside that Cloudflare Container so there is zero hype:

- **What it IS:** A **complete, real upstream Kubernetes `v1.32.2` control plane** — `etcd v3.5.17`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, plus **`kwok v0.7.0`** (Kubernetes WithOut Kubelet, an official Kubernetes SIGs controller that simulates worker nodes so Deployments genuinely create ReplicaSets and scheduled `Running` Pods), plus our Go **KubeGuard** admission & drift-healing engine.
- **What it is NOT:** Real container-executing worker nodes (`kubelet` + `containerd` + CNI). It will **not** run your customer's Postgres container or Next.js app inside that same Cloudflare Container.

### Why Not Just Run `k3s`?
I looked at `k3s` first. While `k3s` packages everything into one ~71 MB binary, its agent layer expects `containerd`, cgroups, `iptables`, and IP forwarding — primitives that Cloudflare's microVM container sandbox intentionally restricts (`--iptables=false --ip-forward=false`). Running the **official upstream Kubernetes control-plane binaries + `kwok`** directly needs **zero kernel hacks**, gives us full control over admission plugins and RBAC, and boots inside Cloudflare's managed `cloudflare/debian-trixie` base image with **no local Dockerfile or Docker daemon required**.

---

## The Architecture (Simple Enough to Sketch on a Napkin)

```text
kubectl (admin or scoped developer kubeconfig)
   │  HTTPS (or raw TCP via Cloudflare Spectrum connect() handler)
   ▼
Cloudflare Worker  ──[401 if unauth | 403 if developer hits /_admin/*]
   │
   ▼
Durable Object (KubeClusterDO)
   ├── SQLite storage: saves latest Container Snapshot ID
   ├── Auto-wake: if container is asleep/destroyed, boots from snapshot automatically
   └── 10-minute inactivity timeout -> scales to ZERO when idle
   │
   ▼
Cloudflare Container (cloudflare/debian-trixie, standard-2)
   ├── :8080  Verified-TLS HTTP -> HTTPS loopback bridge
   ├── :6443  Upstream kube-apiserver v1.32.2 (RBAC + Mutating & Validating Webhooks)
   ├── :2379  Upstream etcd v3.5.17 (persisted inside Container Snapshots)
   ├──        kube-controller-manager + kube-scheduler + kwok (2 virtual edge nodes)
   └── :8443  kubeguard-manager (/mutate, /validate, Server-Side Apply reconciler)
```

### Why Two Ingress Paths?
1. **HTTPS today ($5/month Workers Paid, zero upgrades):** `kube-apiserver` speaks TLS only on `:6443`, while Cloudflare's `container.getTcpPort(port).fetch()` talks HTTP to container ports. Adding a 30-line Go reverse proxy inside `kubeguard-manager` bridges `:8080` → `https://127.0.0.1:6443` while strictly validating our pure-Go ECDSA P-256 cluster CA. Standard `kubectl` works out of the box against `*.workers.dev`.
2. **Raw Inbound TCP ready (`connect(socket)`):** The exact same Worker also exports Cloudflare's new `connect()` handler, piping raw TCP bytes straight to `kube-apiserver:6443` with zero TLS termination. Attach a Pro/Business zone via Cloudflare Spectrum (`Workers (tcp)`) and native **mTLS client-certificate `kubectl`** works untouched.

---

## The Real Kubernetes Bug This Caught in 5 Minutes

All of my Go unit tests against `httptest.Server` passed with 70–100% coverage. The very first time `kubeguard-manager` talked to the **real** `kube-apiserver` inside Cloudflare Containers, Server-Side Apply failed immediately:

```text
SSA patch failed (415): Unsupported Media Type
```

In Kubernetes, Server-Side Apply **rejects** `Content-Type: application/apply-patch+json`. You must send:

```text
Content-Type: application/apply-patch+yaml
```

Even when your request payload is pure JSON (because JSON is a valid subset of YAML 1.2). Testing against a real control plane caught a bug that mock unit tests would have hidden forever.

---

## Exploring Full Admission Controllers + RBAC + SSA Live

With a real `v1.32.2` control plane running, I tested the entire policy enforcement lifecycle as a **least-privilege `developer` user** (separate from `admin`):

### 1. Scoped RBAC Stops Policy Tampering
Trying to delete a guardrail policy as `developer` fails immediately at `kube-apiserver`:

```text
Error from server (Forbidden): resourcepolicies.policy.timtech4u.dev
"prod-checkout-guardrails" is forbidden: User "developer" cannot delete
resource "resourcepolicies" in API group "policy.timtech4u.dev"
```

### 2. Validating Admission Controller Blocks Unsafe Workloads Before `etcd`
- Deploying `securityContext.privileged: true` → rejected (`Forbidden: disallowed by cluster policy`, reinforced by both `--allow-privileged=false` and `/validate`).
- Deploying an unpinned `nginx:latest` image in `production` → rejected live by our Go webhook:

```text
admission webhook "validate.policy.timtech4u.dev" denied the request:
kubeguard policy requires a pinned image tag or digest for container "app" (refusing "nginx:latest")
```

### 3. Mutating Admission Controller + Real Pod Scheduling
Deploying a non-compliant `checkout-api` (`replicas: 1`, `cpu: 50m`, `memory: 64Mi`) with a pinned image (`nginx:1.27-alpine`) triggers `/mutate`, enforcing `replicas: 3`, `requests.cpu: 500m`, `requests.memory: 512Mi`, `limits.cpu: 1`, and label `cost-center=core-infra`. `kube-controller-manager` immediately spins up 3 Pods, `kube-scheduler` places them across `cf-edge-node-01` and `cf-edge-node-02`, and `kwok` brings all 3 to `1/1 Running`.

When `developer` later pushes `v2` bumping the image to `nginx:1.27.3-alpine` while trying to downgrade back to `replicas: 1` and `cpu: 25m`, **the image and user annotations update cleanly while KubeGuard's resource and replica guardrails persist.**

### 4. Retroactive Server-Side Apply Drift Healing
Creating `billing-worker` *before* its `ResourcePolicy` exists proves the background controller heals pre-existing drift via `PATCH ?fieldManager=kubeguard-controller&force=true` (`application/apply-patch+yaml`)—and our Kubernetes quantity canonicalizer (`1000m == 1`) avoids infinite patch loops. Inspecting `managedFields` confirms clean field ownership split: `kubeguard-controller (Apply)` owns only the guardrail fields, while `kubectl-client-side-apply` retains ownership of `image` and user annotations.

---

## The Wildest Part: Surviving Full Container Destruction via Durable Object Snapshots

Normally, Cloudflare Containers have ephemeral local disks—when a container sleeps or stops, `/var/lib/k8s/etcd` vanishes.

To make the cluster genuinely persistent across scale-to-zero, I added a crash-consistent checkpoint + auto-wake loop inside `KubeClusterDO`:

1. **`POST /_admin/checkpoint`** gracefully `SIGTERM`s the daemons (flushing `etcd` cleanly to disk), calls `container.snapshotContainer()` (~138 MB immutable snapshot, currently free in public beta), stores the `snapshot.id` inside **Durable Object SQLite**, and restarts the daemons.
2. **`POST /_admin/stop`** calls `container.destroy()` — **completely deleting the container VM (0 live instances running).**
3. **Plain `kubectl get nodes,rpol,deploy,pods -n production`** hits the Worker with no manual bootstrap. The Durable Object sees the container is gone, boots a fresh container from `containerSnapshot: { id }`, starts the already-installed binaries, and serves the exact pre-destruction state:

```text
NAME                   STATUS   ROLES   AGE   VERSION
node/cf-edge-node-01   Ready    agent   10m   v1.32.2-kwok
node/cf-edge-node-02   Ready    agent   10m   v1.32.2-kwok

NAME                                                           TARGETNS     MINREPLICAS   ENFORCED
resourcepolicy.policy.timtech4u.dev/prod-billing-guardrails    production   2             1
resourcepolicy.policy.timtech4u.dev/prod-checkout-guardrails   production   3             1

NAME                             READY   UP-TO-DATE   AVAILABLE   IMAGES
deployment.apps/billing-worker   2/2     2            2           nginx:1.27-alpine
deployment.apps/checkout-api     3/3     3            3           nginx:1.27.3-alpine

NAME                                 READY   STATUS    NODE
pod/billing-worker-658647f57-gbxxf   1/1     Running   cf-edge-node-02
pod/billing-worker-658647f57-zv9lj   1/1     Running   cf-edge-node-01
pod/checkout-api-575cd7bf-646md      1/1     Running   cf-edge-node-02
pod/checkout-api-575cd7bf-g2dfb      1/1     Running   cf-edge-node-01
pod/checkout-api-575cd7bf-hjcwm      1/1     Running   cf-edge-node-01
```

---

## Honest Security & Production Verdict

Is this secure and production-ready? **It depends entirely on what you use it for.**

### Where It's Already Strong
- **Strict edge authentication:** Two-tier constant-time Bearer token validation (`admin` vs. `developer`), rejecting unauthenticated traffic (`401`) and blocking `developer` from `/_admin/*` (`403`) before waking the container.
- **Least-privilege Kubernetes RBAC + verified internal TLS:** `developer` cannot touch policies or webhooks; internal API/webhook hops verify a pure-Go ECDSA P-256 CA.
- **Per-cluster microVM isolation + scale-to-zero:** Each Durable Object maps 1:1 to an isolated Linux microVM that auto-sleeps after 10 minutes idle.

### What You Must Still Harden Before Serving External Tenants
1. **Bake a signed container image:** Replace runtime binary upload (`/_admin/upload-manager`) with a pre-built signed OCI image once deploying via Workers Builds or Docker.
2. **Automate continuous checkpointing (or external `kine`):** Snapshots persist state as of the last checkpoint (manual or periodic Durable Object alarm). Uncheckpointed writes before an unexpected crash are lost unless you back `kube-apiserver` with `kine` + external Postgres/D1.
3. **Never share one container across untrusted tenants:** Under Cloudflare's `durable_object` scheduling policy, processes inside a container retain Linux root capabilities regardless of UID. Strictly isolate one Durable Object (one microVM) per tenant, and front public endpoints with Cloudflare Access / WAF.
4. **Upgrade auth to OIDC or Spectrum mTLS:** Replace static `tokens.csv` with short-lived OIDC JWTs or raw mTLS over Spectrum TCP (`connect()`).

---

## Where This Architecture Genuinely Shines

- **Hosted, Zero-Docker `envtest` for CI/CD:** Spin up an isolated Kubernetes `v1.32` control plane per GitHub PR to test Go operators, CRDs, Kyverno/OPA policies, and admission webhooks—then scale to zero.
- **Scheduler & Controller Load Testing:** Pair `kube-scheduler` + `kwok` inside Cloudflare Containers to simulate hundreds of virtual edge nodes for pennies.
- **Split-Plane Hosted Control Planes:** Run lightweight control planes on Cloudflare (exposed via Spectrum TCP `connect()` or Cloudflare Tunnel) while real worker nodes (`kubelet`) join from bare metal, Hetzner, AWS, or GCP.
- *(And if you just want to host regular customer apps on Cloudflare? Skip Kubernetes completely and use **Workers for Platforms + Cloudflare Containers** natively.)*

---

*Full Go admission controller, multi-environment GKE/EKS Terraform stacks, and the 1-command Cloudflare E2E harness will be linked here once published: `[GitHub Repo URL — add when Timtech4u/kubeguard-runtime goes public]`.*
