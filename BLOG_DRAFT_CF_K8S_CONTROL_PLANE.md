# I Ran Kubernetes 1.32 Inside a $5 Cloudflare Container

*A persistent, scale-to-zero Kubernetes control plane with Durable Object snapshots, plus the real experiments I ran to prove it works.*

Most engineers assume spinning up a real Kubernetes API server means installing Docker and `kind` locally (burning laptop RAM), or paying by the hour for a managed GKE or EKS cluster.

I wanted to see how far I could push Cloudflare's **Cloudflare Containers** and **Durable Objects** on the standard **$5/month Workers Paid plan**, with **zero local Docker** and **real state that survives scale-to-zero**.

It worked better than I expected. I destroyed the container completely (zero live instances running), waited three seconds, and ran plain `kubectl get nodes,rpol,deploy,pods -n production` from my laptop. The Durable Object automatically woke a brand-new container from a 138 MB snapshot and handed back every CRD, Deployment, and Running Pod intact.

Here is how it fits together, the real experiments I ran to prove this isn't a toy mock, and an honest breakdown of what it can (and can't) replace.

## First: What Actually Runs Inside the Container?

Let's keep this 100% honest and easy to follow:

- **What it IS:** A real upstream **Kubernetes `v1.32.2` control plane** (`etcd v3.5.17`, `kube-apiserver`, `kube-controller-manager`, and `kube-scheduler`), paired with **`kwok v0.7.0`** (the official Kubernetes SIGs virtual node controller so Deployments genuinely schedule Pods onto virtual edge nodes) and a Go admission and reconciliation controller (`kubeguard-manager`).
- **What it is NOT:** Real container-executing worker nodes (`kubelet`, `containerd`, CNI). It won't run your customer's Postgres database or web server Pods inside that same Cloudflare Container.

### Why Upstream Binaries + `kwok` Instead of `k3s`?

`k3s` is great on a VPS, but its agent expects `containerd`, cgroups, `iptables`, and IP forwarding. Cloudflare's container sandbox restricts those kernel primitives by design (`--iptables=false --ip-forward=false`). Running the official upstream control-plane binaries directly needs zero kernel hacks and boots inside Cloudflare's managed `cloudflare/debian-trixie` image with **no local Dockerfile or Docker daemon required**.

## How the Pieces Connect

```text
kubectl (admin or scoped developer kubeconfig)
  |  HTTPS (or raw TCP via Cloudflare Spectrum connect() handler)
  v
Cloudflare Worker  [401 if unauth | 403 if developer hits /_admin/*]
  v
Durable Object (KubeClusterDO)
  - SQLite storage: tracks latest Container Snapshot ID
  - Auto-wake: boots from snapshot automatically on the next kubectl call
  - 10-minute inactivity timeout -> scales to ZERO when idle
  v
Cloudflare Container (cloudflare/debian-trixie, standard-2)
  - :8080  Verified-TLS HTTP -> HTTPS loopback bridge
  - :6443  Upstream kube-apiserver v1.32.2 (RBAC + Admission Webhooks)
  - :2379  Upstream etcd v3.5.17 (persisted via Container Snapshots)
  -        kube-controller-manager + kube-scheduler + kwok (2 edge nodes)
  - :8443  kubeguard-manager (/mutate, /validate, Server-Side Apply loop)
```

Because `kube-apiserver` speaks TLS only on `:6443` while Cloudflare Containers' `getTcpPort(port).fetch()` speaks HTTP to container ports, a 30-line Go reverse proxy bridges `:8080` to `https://127.0.0.1:6443` while strictly verifying a pure-Go ECDSA P-256 cluster CA. That makes standard `kubectl` work today on the $5 Workers Paid plan with zero upgrades. The exact same Worker also exports Cloudflare's new inbound TCP `connect(socket)` handler pointing at `:6443`, ready for native mTLS `kubectl` if you attach a Spectrum Pro or Business domain later.

## 6 Real Things I Explored to Prove the Cluster Actually Works

Rather than stopping at `kubectl version`, I ran six real-world Kubernetes workflows against the cluster from my Mac:

### 1. Catching a Real Kubernetes API Bug That Mock Tests Missed

Every Go unit test against `httptest.Server` had passed with 70% to 100% coverage. On the very first run against real `kube-apiserver`, my Server-Side Apply reconciler failed immediately with:

```text
415: Unsupported Media Type
```

Real Kubernetes Server-Side Apply rejects `Content-Type: application/apply-patch+json`. It strictly requires `Content-Type: application/apply-patch+yaml`, even when the body is JSON (since JSON is valid YAML 1.2). Running a real control plane caught that in five minutes.

### 2. Blocking Bad Deployments Live With a Validating Admission Controller

I deployed a Go `ValidatingAdmissionWebhook` (`/validate`) and tried pushing two unsafe Deployments as a regular `developer` user:
- A container with `securityContext.privileged: true` was rejected immediately (`Forbidden: disallowed by cluster policy`).
- A container using an unpinned `nginx:latest` image in `production` was blocked before ever reaching `etcd`:

```text
admission webhook "validate.policy.timtech4u.dev" denied the request:
kubeguard policy requires a pinned image tag or digest for container "app" (refusing "nginx:latest")
```

### 3. Making Overrides Survive Conflicting `kubectl apply` Calls

With a `MutatingAdmissionWebhook` (`/mutate`) and a custom `ResourcePolicy` CRD in place, I applied a non-compliant `checkout-api` Deployment requesting `replicas: 1` and `cpu: 50m`. KubeGuard intercepted it on admission and enforced `replicas: 3`, `requests.cpu: 500m`, `requests.memory: 512Mi`, `limits.cpu: 1`, and label `cost-center=core-infra`.

Then I pushed a conflicting update bumping the image to `nginx:1.27.3-alpine` while trying to downgrade back to `replicas: 1` and `cpu: 25m`. **The image update went through cleanly, while KubeGuard's replica and resource overrides persisted.**

### 4. Real Pod Scheduling Across Virtual Edge Nodes

With `kube-controller-manager`, `kube-scheduler`, and `kwok` running inside the container, applying `checkout-api` didn't stop at a Deployment object: Kubernetes spun up a ReplicaSet, `kube-scheduler` bin-packed all 3 Pods across `cf-edge-node-01` and `cf-edge-node-02`, and `kubectl get pods -o wide` reported `3/3 Running`.

### 5. Retroactive Drift Healing & Field Ownership (`managedFields`)

Next, I created `billing-worker` *before* its `ResourcePolicy` existed so the admission webhook wouldn't see it at creation time. Seconds after creating the policy, KubeGuard's background Server-Side Apply controller healed `billing-worker` in-place (`fieldManager=kubeguard-controller&force=true`). Inspecting `kubectl get deploy --show-managed-fields` proved `kubeguard-controller` owned only the guardrail fields while `kubectl` kept ownership of `image` and user annotations. Adding Kubernetes quantity canonicalization (`1000m == 1`) kept drift corrections at `0` after convergence.

### 6. Locking Down Policies With Scoped RBAC & Surviving Full Container Destruction

Two final tests pushed this past toy-demo territory:
- **Scoped RBAC:** Running `kubectl delete rpol prod-checkout-guardrails` with the `developer` token returned `403 Forbidden`, and hitting `/_admin/*` at the Worker edge returned `403` before even waking the container.
- **Destroy & Auto-Wake:** I ran `POST /_admin/checkpoint` (flushing `etcd` cleanly into a 138 MB immutable Cloudflare Container Snapshot and saving the snapshot ID in Durable Object SQLite), then ran `POST /_admin/stop` to **destroy the container completely (`0` live instances)**. Three seconds later, a plain `kubectl get nodes,rpol,deploy,pods -n production` call automatically woke a fresh container from the snapshot and returned every node, policy, deployment, and all 5 Running Pods intact:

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

## Security & Practical Limits (No Hype)

- **Great today for:** Zero-Docker ephemeral CI control planes (hosted `envtest` per PR), testing admission controllers, CRDs, Kyverno/OPA policies, and Go operators, `kwok` scheduler load testing, or split-plane setups where real worker nodes live on bare metal, AWS, or GCP and connect back via Spectrum TCP or Cloudflare Tunnel.
- **Not a replacement for:** Running live customer application Pods inside Cloudflare Containers. If you want multi-tenant app hosting on Cloudflare, skip Kubernetes and use **Workers for Platforms + Cloudflare Containers** natively.
- **Before exposing to external tenants:** Bake the binaries into a signed OCI image (removing runtime upload endpoints), pair snapshots with periodic checkpoint alarms or external `kine`, keep strict **1 Durable Object = 1 microVM per tenant** isolation (Cloudflare's `durable_object` container policy retains root capabilities inside the container regardless of UID), and upgrade static tokens to OIDC or Spectrum mTLS.

*Full Go admission controller, multi-environment Terraform stacks, and the 1-command Cloudflare verification harness are open source at https://github.com/Timtech4u/kubeguard-runtime.*
