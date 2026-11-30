#!/usr/bin/env bash
set -euo pipefail

CLUSTER_NAME="${CLUSTER_NAME:-kubeguard-e2e}"
IMAGE_TAG="${IMAGE_TAG:-kubeguard-runtime:e2e}"
KEEP_CLUSTER="${KEEP_CLUSTER:-false}"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_DIR"
  if [[ "$KEEP_CLUSTER" != "true" ]]; then
    echo "==> Tearing down kind cluster ${CLUSTER_NAME}..."
    kind delete cluster --name "$CLUSTER_NAME" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

for bin in docker kind kubectl openssl; do
  command -v "$bin" >/dev/null 2>&1 || { echo "ERROR: required binary '$bin' not found in PATH" >&2; exit 1; }
done

echo "==> 1. Creating ephemeral kind Kubernetes cluster (${CLUSTER_NAME})..."
kind delete cluster --name "$CLUSTER_NAME" >/dev/null 2>&1 || true
kind create cluster --name "$CLUSTER_NAME" --wait 120s
KCTX="kind-${CLUSTER_NAME}"

echo "==> 2. Building container image (${IMAGE_TAG}) and loading into kind..."
docker build -t "$IMAGE_TAG" .
kind load docker-image "$IMAGE_TAG" --name "$CLUSTER_NAME"

echo "==> 3. Generating self-signed CA & TLS certificate for kubeguard-webhook.kubeguard-system.svc..."
cat > "$TMP_DIR/csr.conf" << 'EOF'
[req]
distinguished_name = req_distinguished_name
req_extensions = v3_req
prompt = no
[req_distinguished_name]
CN = kubeguard-webhook.kubeguard-system.svc
[v3_req]
keyUsage = critical, digitalSignature, keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName = @alt_names
[alt_names]
DNS.1 = kubeguard-webhook
DNS.2 = kubeguard-webhook.kubeguard-system
DNS.3 = kubeguard-webhook.kubeguard-system.svc
DNS.4 = kubeguard-webhook.kubeguard-system.svc.cluster.local
EOF

openssl genrsa -out "$TMP_DIR/ca.key" 2048 >/dev/null 2>&1
openssl req -x509 -new -nodes -key "$TMP_DIR/ca.key" -subj "/CN=kubeguard-ca" -days 7 -out "$TMP_DIR/ca.crt" >/dev/null 2>&1
openssl genrsa -out "$TMP_DIR/tls.key" 2048 >/dev/null 2>&1
openssl req -new -key "$TMP_DIR/tls.key" -out "$TMP_DIR/tls.csr" -config "$TMP_DIR/csr.conf" >/dev/null 2>&1
openssl x509 -req -in "$TMP_DIR/tls.csr" -CA "$TMP_DIR/ca.crt" -CAkey "$TMP_DIR/ca.key" -CAcreateserial \
  -out "$TMP_DIR/tls.crt" -days 7 -extensions v3_req -extfile "$TMP_DIR/csr.conf" >/dev/null 2>&1

CA_B64="$(base64 < "$TMP_DIR/ca.crt" | tr -d '\n')"

echo "==> 4. Installing ResourcePolicy CRD, TLS secret, and kubeguard-runtime webhook/controller..."
kubectl --context "$KCTX" apply -f deploy/crd/resourcepolicy-crd.yaml
kubectl --context "$KCTX" create namespace kubeguard-system --dry-run=client -o yaml | kubectl --context "$KCTX" apply -f -
kubectl --context "$KCTX" -n kubeguard-system create secret tls kubeguard-webhook-tls \
  --cert="$TMP_DIR/tls.crt" --key="$TMP_DIR/tls.key" --dry-run=client -o yaml | kubectl --context "$KCTX" apply -f -

sed \
  -e "s|ghcr.io/timtech4u/kubeguard-runtime:v0.1.0|${IMAGE_TAG}|g" \
  -e "s|REPLACE_WITH_BASE64_CA_CERT|${CA_B64}|g" \
  deploy/manifests/kubeguard-webhook.yaml > "$TMP_DIR/manifests.yaml"

kubectl --context "$KCTX" apply -f "$TMP_DIR/manifests.yaml"
kubectl --context "$KCTX" -n kubeguard-system rollout status deployment/kubeguard-webhook --timeout=120s

echo "==> 5. Creating 'production' namespace and applying sample ResourcePolicy..."
kubectl --context "$KCTX" create namespace production --dry-run=client -o yaml | kubectl --context "$KCTX" apply -f -
kubectl --context "$KCTX" apply -f deploy/examples/resourcepolicy-prod.yaml
sleep 6

echo "==> 6. Applying a NON-COMPLIANT Deployment (replicas=1, cpu=50m) and verifying Admission Mutation..."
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

kubectl --context "$KCTX" apply -f "$TMP_DIR/deploy-v1.yaml"

GOT_REP="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.spec.replicas}')"
GOT_CPU="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"
GOT_MEM="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.memory}')"
GOT_LIM_CPU="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.limits.cpu}')"
GOT_LBL="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.metadata.labels.cost-center}')"

echo "    Observed after v1 apply: replicas=${GOT_REP}, req.cpu=${GOT_CPU}, req.mem=${GOT_MEM}, lim.cpu=${GOT_LIM_CPU}, cost-center=${GOT_LBL}"
[[ "$GOT_REP" == "3" ]] || { echo "FAIL: expected replicas=3, got $GOT_REP"; exit 1; }
[[ "$GOT_CPU" == "500m" ]] || { echo "FAIL: expected req.cpu=500m, got $GOT_CPU"; exit 1; }
[[ "$GOT_MEM" == "512Mi" ]] || { echo "FAIL: expected req.mem=512Mi, got $GOT_MEM"; exit 1; }
[[ "$GOT_LIM_CPU" == "1" || "$GOT_LIM_CPU" == "1000m" ]] || { echo "FAIL: expected lim.cpu=1/1000m, got $GOT_LIM_CPU"; exit 1; }
[[ "$GOT_LBL" == "core-infra" ]] || { echo "FAIL: expected label cost-center=core-infra, got $GOT_LBL"; exit 1; }

echo "==> 7. Applying conflicting user update (image bump + downgrade to replicas=1, cpu=25m)..."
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

kubectl --context "$KCTX" apply -f "$TMP_DIR/deploy-v2.yaml"
sleep 6

GOT_IMG="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].image}')"
GOT_ANN="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.metadata.annotations.team\.example\.com/release}')"
GOT_REP2="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.spec.replicas}')"
GOT_CPU2="$(kubectl --context "$KCTX" -n production get deploy checkout-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')"

echo "    Observed after v2 apply: image=${GOT_IMG}, release=${GOT_ANN}, replicas=${GOT_REP2}, req.cpu=${GOT_CPU2}"
[[ "$GOT_IMG" == "nginx:1.27.3-alpine" ]] || { echo "FAIL: user image update was not preserved ($GOT_IMG)"; exit 1; }
[[ "$GOT_ANN" == "v2" ]] || { echo "FAIL: user annotation update was not preserved ($GOT_ANN)"; exit 1; }
[[ "$GOT_REP2" == "3" ]] || { echo "FAIL: override replicas=3 did not persist ($GOT_REP2)"; exit 1; }
[[ "$GOT_CPU2" == "500m" ]] || { echo "FAIL: override req.cpu=500m did not persist ($GOT_CPU2)"; exit 1; }

echo "==> 8. Verifying ResourcePolicy live status & controller metrics..."
kubectl --context "$KCTX" get rpol -A
echo "==> PASS: All live Kubernetes admission mutation & persistence assertions succeeded!"
