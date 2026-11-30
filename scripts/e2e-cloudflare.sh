#!/usr/bin/env bash
set -euo pipefail

WORKER_URL="${WORKER_URL:?set WORKER_URL to your deployed Cloudflare Worker URL}"
TOKEN_FILE="${TOKEN_FILE:?set TOKEN_FILE to path containing K8S_ADMIN_TOKEN}"
DEV_TOKEN_FILE="${DEV_TOKEN_FILE:?set DEV_TOKEN_FILE to path containing K8S_DEV_TOKEN}"
MANAGER_BIN="${MANAGER_BIN:?set MANAGER_BIN to cross-compiled linux/amd64 kubeguard-manager binary}"

ADMIN_TOKEN="$(tr -d '\r\n' < "$TOKEN_FILE")"
DEV_TOKEN="$(tr -d '\r\n' < "$DEV_TOKEN_FILE")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

write_kc() {
  local path="$1" tok="$2"
  cat > "$path" << EOF
apiVersion: v1
kind: Config
clusters:
- name: cf-kubeguard
  cluster:
    server: ${WORKER_URL}
users:
- name: user
  user:
    token: ${tok}
contexts:
- name: cf-kubeguard
  context:
    cluster: cf-kubeguard
    user: user
current-context: cf-kubeguard
EOF
  chmod 600 "$path"
}

write_kc "$TMP_DIR/admin.kubeconfig" "$ADMIN_TOKEN"
write_kc "$TMP_DIR/dev.kubeconfig" "$DEV_TOKEN"

KADMIN=(kubectl --kubeconfig="$TMP_DIR/admin.kubeconfig")
KDEV=(kubectl --kubeconfig="$TMP_DIR/dev.kubeconfig")

echo "==> 1. Verifying edge auth boundaries (public /_health, 401 unauth, 403 dev->admin)..."
curl -fsS "${WORKER_URL}/_health"
echo
UNAUTH_CODE="$(curl -s -o /dev/null -w '%{http_code}' "${WORKER_URL}/version")"
DEV_ADMIN_CODE="$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer ${DEV_TOKEN}" "${WORKER_URL}/_admin/status")"
echo "    Unauthenticated /version: ${UNAUTH_CODE} | Developer /_admin/status: ${DEV_ADMIN_CODE}"
[[ "$UNAUTH_CODE" == "401" ]] || { echo "FAIL: expected 401"; exit 1; }
[[ "$DEV_ADMIN_CODE" == "403" ]] || { echo "FAIL: expected 403 for developer hitting /_admin"; exit 1; }

echo "==> 2. Streaming cross-compiled kubeguard-manager binary into Cloudflare Container..."
curl -fsS -X POST "${WORKER_URL}/_admin/upload-manager" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  --data-binary "@${MANAGER_BIN}"
echo

echo "==> 3. Bootstrapping Kubernetes v1.32.2 full control plane + kwok virtual nodes + Admission Webhooks..."
curl -fsS --max-time 240 -X POST "${WORKER_URL}/_admin/bootstrap" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}"
echo

echo "==> 4. Verifying Kubernetes v1.32.2 version & kwok virtual edge nodes..."
"${KADMIN[@]}" version
"${KADMIN[@]}" get nodes -o wide

echo "==> 5. Applying ResourcePolicy CRD & prod-checkout-guardrails (as admin)..."
"${KADMIN[@]}" apply -f deploy/crd/resourcepolicy-crd.yaml
"${KADMIN[@]}" -n production delete deploy checkout-api billing-worker --ignore-not-found >/dev/null 2>&1 || true
"${KADMIN[@]}" -n production delete rpol prod-billing-guardrails --ignore-not-found >/dev/null 2>&1 || true
"${KADMIN[@]}" apply -f deploy/examples/resourcepolicy-prod.yaml
sleep 4

echo "==> 6. Verifying scoped least-privilege RBAC (developer CANNOT tamper with ResourcePolicy)..."
set +e
RBAC_OUT="$("${KDEV[@]}" -n production delete rpol prod-checkout-guardrails 2>&1)"
RBAC_RC=$?
set -e
echo "    Developer delete rpol exit=${RBAC_RC}: ${RBAC_OUT}"
[[ "$RBAC_RC" -ne 0 ]] || { echo "FAIL: developer should NOT be allowed to delete ResourcePolicy"; exit 1; }

echo "==> 7. Testing ValidatingAdmissionWebhook (rejects privileged containers & :latest images)..."
cat > "$TMP_DIR/bad-privileged.yaml" << 'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: bad-priv
  namespace: production
spec:
  replicas: 1
  selector:
    matchLabels: { app: bad-priv }
  template:
    metadata:
      labels: { app: bad-priv }
    spec:
      containers:
        - name: app
          image: nginx:1.27-alpine
          securityContext:
            privileged: true
EOF
set +e
PRIV_OUT="$("${KDEV[@]}" apply -f "$TMP_DIR/bad-privileged.yaml" 2>&1)"
PRIV_RC=$?
set -e
echo "    Privileged deploy exit=${PRIV_RC}: ${PRIV_OUT}"
[[ "$PRIV_RC" -ne 0 && ( "$PRIV_OUT" == *"denies privileged"* || "$PRIV_OUT" == *"disallowed by cluster policy"* ) ]] || { echo "FAIL: privileged container was not denied"; exit 1; }

cat > "$TMP_DIR/bad-latest.yaml" << 'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: bad-latest
  namespace: production
spec:
  replicas: 1
  selector:
    matchLabels: { app: bad-latest }
  template:
    metadata:
      labels: { app: bad-latest }
    spec:
      containers:
        - name: app
          image: nginx:latest
EOF
set +e
LATEST_OUT="$("${KDEV[@]}" apply -f "$TMP_DIR/bad-latest.yaml" 2>&1)"
LATEST_RC=$?
set -e
echo "    :latest deploy exit=${LATEST_RC}: ${LATEST_OUT}"
[[ "$LATEST_RC" -ne 0 && "$LATEST_OUT" == *"pinned image tag"* ]] || { echo "FAIL: ValidatingWebhook did not deny :latest image"; exit 1; }

echo "==> 8. Deploying non-compliant checkout-api as developer (MutatingWebhook + kube-scheduler + kwok Pods)..."
cat > "$TMP_DIR/deploy-v1.yaml" << 'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout-api
  namespace: production
  labels:
    tier: payments
    app: checkout
  annotations:
    team.example.com/release: "v1"
spec:
  replicas: 1
  selector:
    matchLabels: { app: checkout }
  template:
    metadata:
      labels: { app: checkout }
    spec:
      containers:
        - name: app
          image: nginx:1.27-alpine
          resources:
            requests:
              cpu: "50m"
              memory: "64Mi"
EOF
"${KDEV[@]}" apply -f "$TMP_DIR/deploy-v1.yaml"
sleep 4

GOT_REP="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.replicas}')"
GOT_CPU="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"
GOT_LIM_CPU="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.limits.cpu}')"
RUNNING_PODS="$("${KDEV[@]}" -n production get pods -l app=checkout --field-selector=status.phase=Running --no-headers | wc -l | tr -d ' ')"
echo "    After v1 apply: replicas=${GOT_REP}, req.cpu=${GOT_CPU}, lim.cpu=${GOT_LIM_CPU}, runningPods=${RUNNING_PODS}"
"${KDEV[@]}" -n production get pods -o wide
[[ "$GOT_REP" == "3" && "$GOT_CPU" == "500m" ]] || { echo "FAIL: MutatingWebhook overrides missing"; exit 1; }
[[ "$RUNNING_PODS" == "3" ]] || { echo "FAIL: expected 3 Running Pods scheduled via kube-scheduler+kwok, got $RUNNING_PODS"; exit 1; }

echo "==> 9. Applying conflicting update as developer (image bump + attempted downgrade)..."
cat > "$TMP_DIR/deploy-v2.yaml" << 'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout-api
  namespace: production
  labels:
    tier: payments
    app: checkout
  annotations:
    team.example.com/release: "v2"
spec:
  replicas: 1
  selector:
    matchLabels: { app: checkout }
  template:
    metadata:
      labels: { app: checkout }
    spec:
      containers:
        - name: app
          image: nginx:1.27.3-alpine
          resources:
            requests:
              cpu: "25m"
              memory: "32Mi"
EOF
"${KDEV[@]}" apply -f "$TMP_DIR/deploy-v2.yaml"
sleep 4
GOT_IMG="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].image}')"
GOT_ANN="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.metadata.annotations.team\.example\.com/release}')"
GOT_REP2="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.replicas}')"
GOT_CPU2="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"
echo "    After v2 apply: image=${GOT_IMG}, release=${GOT_ANN}, replicas=${GOT_REP2}, req.cpu=${GOT_CPU2}"
[[ "$GOT_IMG" == "nginx:1.27.3-alpine" && "$GOT_ANN" == "v2" && "$GOT_REP2" == "3" && "$GOT_CPU2" == "500m" ]] || { echo "FAIL: v2 persistence mismatch"; exit 1; }

echo "==> 10. Retroactive Server-Side Apply (SSA) drift healing on pre-existing billing-worker..."
cat > "$TMP_DIR/deploy-billing.yaml" << 'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: billing-worker
  namespace: production
  labels:
    tier: billing
    app: billing
  annotations:
    team.example.com/owner: "finance-eng"
spec:
  replicas: 1
  selector:
    matchLabels: { app: billing }
  template:
    metadata:
      labels: { app: billing }
    spec:
      containers:
        - name: app
          image: nginx:1.27-alpine
          resources:
            requests:
              cpu: "50m"
              memory: "64Mi"
EOF
"${KDEV[@]}" apply -f "$TMP_DIR/deploy-billing.yaml"

cat > "$TMP_DIR/policy-billing.yaml" << 'EOF'
apiVersion: policy.timtech4u.dev/v1alpha1
kind: ResourcePolicy
metadata:
  name: prod-billing-guardrails
  namespace: production
spec:
  targetNamespace: production
  matchLabels:
    tier: billing
  minReplicas: 2
  mandatoryLabels:
    cost-center: billing-core
  containerOverrides:
    app:
      requests:
        cpu: "250m"
        memory: "256Mi"
      limits:
        cpu: "500m"
        memory: "512Mi"
EOF
"${KADMIN[@]}" apply -f "$TMP_DIR/policy-billing.yaml"
sleep 5

B_REP="$("${KDEV[@]}" -n production get deploy billing-worker -o jsonpath='{.spec.replicas}')"
B_CPU="$("${KDEV[@]}" -n production get deploy billing-worker -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"
echo "    After retroactive SSA reconcile: replicas=${B_REP}, req.cpu=${B_CPU}"
[[ "$B_REP" == "2" && "$B_CPU" == "250m" ]] || { echo "FAIL: retroactive SSA did not heal billing-worker"; exit 1; }

echo "==> 11. DURABLE OBJECT PERSISTENCE PROOF: Checkpoint -> Destroy Container -> Auto-Wake on kubectl!"
curl -fsS --max-time 120 -X POST -H "Authorization: Bearer ${ADMIN_TOKEN}" "${WORKER_URL}/_admin/checkpoint"
echo
curl -fsS -X POST -H "Authorization: Bearer ${ADMIN_TOKEN}" "${WORKER_URL}/_admin/stop"
echo
echo "    Container DESTROYED (0 live instances). Waiting 3s, then sending plain kubectl command (no bootstrap)..."
sleep 3

RESTORED_RPOL="$("${KDEV[@]}" -n production get rpol --no-headers | wc -l | tr -d ' ')"
RESTORED_DEP="$("${KDEV[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.replicas}:{.spec.template.spec.containers[0].image}')"
echo "    AUTO-WOKE FROM DURABLE OBJECT SNAPSHOT! ResourcePolicies=${RESTORED_RPOL}, checkout-api=${RESTORED_DEP}"
"${KDEV[@]}" get nodes,rpol,deploy,pods -n production -o wide
[[ "$RESTORED_RPOL" == "2" && "$RESTORED_DEP" == "3:nginx:1.27.3-alpine" ]] || { echo "FAIL: state did not survive destroy & auto-wake"; exit 1; }

echo "--- KubeGuard Live Metrics ---"
curl -fsS -H "Authorization: Bearer ${ADMIN_TOKEN}" "${WORKER_URL}/_kubeguard/metrics"
echo "==> PASS: All 11 beyond-limits Kubernetes + Cloudflare Durable Object persistence assertions succeeded!"
