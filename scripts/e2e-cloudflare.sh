#!/usr/bin/env bash
set -euo pipefail

WORKER_URL="${WORKER_URL:?set WORKER_URL to your deployed Cloudflare Worker URL}"
TOKEN_FILE="${TOKEN_FILE:?set TOKEN_FILE to path containing K8S_ADMIN_TOKEN}"
MANAGER_BIN="${MANAGER_BIN:?set MANAGER_BIN to cross-compiled linux/amd64 kubeguard-manager binary}"

TOKEN="$(tr -d '\r\n' < "$TOKEN_FILE")"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

# Build isolated temporary kubeconfig so host ~/.kube/config is NEVER touched
cat > "$TMP_DIR/kubeconfig" << EOF
apiVersion: v1
kind: Config
clusters:
- name: cf-kubeguard
  cluster:
    server: ${WORKER_URL}
users:
- name: admin
  user:
    token: ${TOKEN}
contexts:
- name: cf-kubeguard
  context:
    cluster: cf-kubeguard
    user: admin
current-context: cf-kubeguard
EOF
chmod 600 "$TMP_DIR/kubeconfig"

KCTL=(kubectl --kubeconfig="$TMP_DIR/kubeconfig")

echo "==> 1. Verifying Worker public health & auth boundary..."
curl -fsS "${WORKER_URL}/_health"
echo
UNAUTH_CODE="$(curl -s -o /dev/null -w '%{http_code}' "${WORKER_URL}/version")"
echo "    Unauthenticated /version HTTP status: ${UNAUTH_CODE}"
[[ "$UNAUTH_CODE" == "401" ]] || { echo "FAIL: expected 401 for unauthenticated request"; exit 1; }

echo "==> 2. Streaming cross-compiled kubeguard-manager binary into Cloudflare Container..."
curl -fsS -X POST "${WORKER_URL}/_admin/upload-manager" \
  -H "Authorization: Bearer ${TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  --data-binary "@${MANAGER_BIN}"
echo

echo "==> 3. Bootstrapping real etcd + upstream kube-apiserver + kubeguard-manager inside Cloudflare Container..."
curl -fsS --max-time 180 -X POST "${WORKER_URL}/_admin/bootstrap" \
  -H "Authorization: Bearer ${TOKEN}"
echo

echo "==> 4. Running live kubectl version against Cloudflare Containers Kubernetes API..."
"${KCTL[@]}" version

echo "==> 5. Applying ResourcePolicy CRD, 'production' namespace, and sample ResourcePolicy..."
"${KCTL[@]}" apply -f deploy/crd/resourcepolicy-crd.yaml
"${KCTL[@]}" create namespace production --dry-run=client -o yaml | "${KCTL[@]}" apply -f -
"${KCTL[@]}" -n production delete deploy checkout-api billing-worker --ignore-not-found >/dev/null 2>&1 || true
"${KCTL[@]}" -n production delete rpol prod-billing-guardrails --ignore-not-found >/dev/null 2>&1 || true
"${KCTL[@]}" apply -f deploy/examples/resourcepolicy-prod.yaml
sleep 4

echo "==> 6. Applying NON-COMPLIANT Deployment (replicas=1, cpu=50m, memory=64Mi)..."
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
    matchLabels:
      app: checkout
  template:
    metadata:
      labels:
        app: checkout
    spec:
      containers:
        - name: app
          image: nginx:1.27-alpine
          resources:
            requests:
              cpu: "50m"
              memory: "64Mi"
EOF

"${KCTL[@]}" apply -f "$TMP_DIR/deploy-v1.yaml"

GOT_REP="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.replicas}')"
GOT_CPU="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"
GOT_MEM="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.memory}')"
GOT_LIM_CPU="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.limits.cpu}')"
GOT_LBL="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.metadata.labels.cost-center}')"

echo "    After v1 apply: replicas=${GOT_REP}, req.cpu=${GOT_CPU}, req.mem=${GOT_MEM}, lim.cpu=${GOT_LIM_CPU}, cost-center=${GOT_LBL}"
[[ "$GOT_REP" == "3" ]] || { echo "FAIL: expected replicas=3, got $GOT_REP"; exit 1; }
[[ "$GOT_CPU" == "500m" ]] || { echo "FAIL: expected req.cpu=500m, got $GOT_CPU"; exit 1; }
[[ "$GOT_MEM" == "512Mi" ]] || { echo "FAIL: expected req.mem=512Mi, got $GOT_MEM"; exit 1; }
[[ "$GOT_LIM_CPU" == "1" || "$GOT_LIM_CPU" == "1000m" ]] || { echo "FAIL: expected lim.cpu=1/1000m, got $GOT_LIM_CPU"; exit 1; }
[[ "$GOT_LBL" == "core-infra" ]] || { echo "FAIL: expected label cost-center=core-infra, got $GOT_LBL"; exit 1; }

echo "==> 7. Applying conflicting user update (image bump + downgrade replicas=1, cpu=25m)..."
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
    matchLabels:
      app: checkout
  template:
    metadata:
      labels:
        app: checkout
    spec:
      containers:
        - name: app
          image: nginx:1.27.3-alpine
          resources:
            requests:
              cpu: "25m"
              memory: "32Mi"
EOF

"${KCTL[@]}" apply -f "$TMP_DIR/deploy-v2.yaml"
sleep 4

GOT_IMG="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].image}')"
GOT_ANN="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.metadata.annotations.team\.example\.com/release}')"
GOT_REP2="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.replicas}')"
GOT_CPU2="$("${KCTL[@]}" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"

echo "    After v2 apply: image=${GOT_IMG}, release=${GOT_ANN}, replicas=${GOT_REP2}, req.cpu=${GOT_CPU2}"
[[ "$GOT_IMG" == "nginx:1.27.3-alpine" ]] || { echo "FAIL: user image not preserved ($GOT_IMG)"; exit 1; }
[[ "$GOT_ANN" == "v2" ]] || { echo "FAIL: user annotation not preserved ($GOT_ANN)"; exit 1; }
[[ "$GOT_REP2" == "3" ]] || { echo "FAIL: replicas override did not persist ($GOT_REP2)"; exit 1; }
[[ "$GOT_CPU2" == "500m" ]] || { echo "FAIL: cpu override did not persist ($GOT_CPU2)"; exit 1; }

echo "==> 8. Testing retroactive Server-Side Apply (SSA) drift healing on a pre-existing Deployment..."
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
    matchLabels:
      app: billing
  template:
    metadata:
      labels:
        app: billing
    spec:
      containers:
        - name: app
          image: nginx:1.27-alpine
          resources:
            requests:
              cpu: "50m"
              memory: "64Mi"
EOF
"${KCTL[@]}" apply -f "$TMP_DIR/deploy-billing.yaml"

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
"${KCTL[@]}" apply -f "$TMP_DIR/policy-billing.yaml"
sleep 5

B_REP="$("${KCTL[@]}" -n production get deploy billing-worker -o jsonpath='{.spec.replicas}')"
B_CPU="$("${KCTL[@]}" -n production get deploy billing-worker -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"
B_ANN="$("${KCTL[@]}" -n production get deploy billing-worker -o jsonpath='{.metadata.annotations.team\.example\.com/owner}')"
B_IMG="$("${KCTL[@]}" -n production get deploy billing-worker -o jsonpath='{.spec.template.spec.containers[0].image}')"
echo "    After retroactive SSA reconcile: replicas=${B_REP}, req.cpu=${B_CPU}, owner=${B_ANN}, image=${B_IMG}"
[[ "$B_REP" == "2" ]] || { echo "FAIL: SSA did not heal billing-worker replicas=2 ($B_REP)"; exit 1; }
[[ "$B_CPU" == "250m" ]] || { echo "FAIL: SSA did not heal billing-worker req.cpu=250m ($B_CPU)"; exit 1; }
[[ "$B_ANN" == "finance-eng" ]] || { echo "FAIL: SSA clobbered user annotation ($B_ANN)"; exit 1; }
[[ "$B_IMG" == "nginx:1.27-alpine" ]] || { echo "FAIL: SSA clobbered user image ($B_IMG)"; exit 1; }

echo "==> 9. Verifying live ResourcePolicy CRD status, Prometheus metrics & SSA managedFields..."
"${KCTL[@]}" get rpol -A
echo "--- KubeGuard Metrics ---"
curl -fsS -H "Authorization: Bearer ${TOKEN}" "${WORKER_URL}/_kubeguard/metrics"
echo "--- ManagedFields on billing-worker (proving kubeguard-controller SSA ownership) ---"
"${KCTL[@]}" -n production get deploy billing-worker --show-managed-fields -o jsonpath='{range .metadata.managedFields[*]}{.manager} ({.operation}) -> {.fieldsV1}{"\n"}{end}'
echo
echo "==> PASS: Full live Kubernetes Admission Webhook + Server-Side Apply E2E verified on Cloudflare Containers!"
