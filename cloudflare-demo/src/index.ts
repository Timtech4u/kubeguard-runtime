import { DurableObject } from "cloudflare:workers";

interface Env {
  KUBE_CLUSTER: DurableObjectNamespace<KubeClusterDO>;
  K8S_ADMIN_TOKEN: string;
  K8S_DEV_TOKEN?: string;
}

interface SnapshotRecord {
  id: string;
  name: string;
  size: number;
  createdAt: string;
}

const INSTANCE_NAME = "kubeguard-primary-v2";
const INACTIVITY_TIMEOUT_MS = 10 * 60 * 1000; // Auto-sleep after 10m idle
const API_BRIDGE_PORT = 8080;
const APISERVER_TLS_PORT = 6443;

function timingSafeEqual(a: string, b: string): boolean {
  const enc = new TextEncoder();
  const ab = enc.encode(a);
  const bb = enc.encode(b);
  if (ab.length !== bb.length) return false;
  let diff = 0;
  for (let i = 0; i < ab.length; i++) {
    diff |= ab[i] ^ bb[i];
  }
  return diff === 0;
}

type AuthRole = "admin" | "developer" | null;

function authenticate(request: Request, env: Env): AuthRole {
  const header = request.headers.get("authorization") || "";
  if (!header.toLowerCase().startsWith("bearer ")) return null;
  const provided = header.slice(7).trim();
  if (!provided) return null;
  if (env.K8S_ADMIN_TOKEN && timingSafeEqual(provided, env.K8S_ADMIN_TOKEN)) {
    return "admin";
  }
  if (env.K8S_DEV_TOKEN && timingSafeEqual(provided, env.K8S_DEV_TOKEN)) {
    return "developer";
  }
  return null;
}

// Node.js runtime script executed inside cloudflare/debian-trixie.
// Modes:
//   ACTION=bootstrap   -> download binaries if missing, mint certs/kubeconfigs, launch full k8s v1.32.2 + kwok + kubeguard, apply webhooks/RBAC/nodes
//   ACTION=start       -> fast start from an already-populated snapshot filesystem (zero downloads, restores existing etcd state!)
//   ACTION=quiesce     -> gracefully SIGTERM all daemons including etcd so /var/lib/k8s/etcd is 100% crash-consistent before snapshotContainer()
const CONTROL_SCRIPT = String.raw`
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync, spawn } = require('node:child_process');
const https = require('node:https');
const http = require('node:http');

const ACTION = process.env.ACTION || 'bootstrap';
const ETCD_VER = 'v3.5.17';
const K8S_VER = 'v1.32.2';
const KWOK_VER = 'v0.7.0';
const BIN_DIR = '/usr/local/bin';
const DATA_DIR = '/var/lib/k8s';
const CERT_DIR = path.join(DATA_DIR, 'certs');
const LOG_DIR = path.join(DATA_DIR, 'logs');
const PID_DIR = path.join(DATA_DIR, 'pids');
const ADMIN_TOKEN = process.env.K8S_ADMIN_TOKEN || '';
const DEV_TOKEN = process.env.K8S_DEV_TOKEN || '';

for (const d of [CERT_DIR, LOG_DIR, PID_DIR, path.join(DATA_DIR, 'etcd')]) {
  fs.mkdirSync(d, { recursive: true });
}

async function downloadFile(url, dest) {
  const res = await fetch(url, { redirect: 'follow' });
  if (!res.ok) throw new Error('Download failed ' + res.status + ' for ' + url);
  const buf = Buffer.from(await res.arrayBuffer());
  fs.writeFileSync(dest, buf);
}

function isPidAlive(pid) {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

async function stopAllDaemons() {
  const order = ['kubeguard-manager', 'kwok', 'kube-scheduler', 'kube-controller-manager', 'kube-apiserver', 'etcd'];
  for (const name of order) {
    const pf = path.join(PID_DIR, name + '.pid');
    if (!fs.existsSync(pf)) continue;
    const pid = parseInt(fs.readFileSync(pf, 'utf8').trim(), 10);
    if (pid > 1 && isPidAlive(pid)) {
      try { process.kill(pid, 'SIGTERM'); } catch {}
      const deadline = Date.now() + 8000;
      while (Date.now() < deadline && isPidAlive(pid)) {
        await new Promise((r) => setTimeout(r, 150));
      }
      if (isPidAlive(pid)) {
        try { process.kill(pid, 'SIGKILL'); } catch {}
      }
    }
    fs.rmSync(pf, { force: true });
  }
}

function waitHttp(url, timeoutMs, caPem) {
  const start = Date.now();
  return new Promise((resolve, reject) => {
    const tick = () => {
      const mod = url.startsWith('https:') ? https : http;
      const opts = { headers: { Authorization: 'Bearer ' + ADMIN_TOKEN }, timeout: 2000 };
      if (caPem) opts.ca = caPem;
      const req = mod.get(url, opts, (res) => {
        let data = '';
        res.on('data', (c) => (data += c));
        res.on('end', () => {
          if (res.statusCode >= 200 && res.statusCode < 300) {
            resolve(data);
          } else if (Date.now() - start > timeoutMs) {
            reject(new Error('Timeout waiting for ' + url + ' (' + res.statusCode + '): ' + data));
          } else {
            setTimeout(tick, 350);
          }
        });
      });
      req.on('error', (err) => {
        if (Date.now() - start > timeoutMs) {
          reject(new Error('Timeout waiting for ' + url + ': ' + err.message));
        } else {
          setTimeout(tick, 350);
        }
      });
    };
    tick();
  });
}

function k8sRequest(method, apiPath, bodyObj, caPem, contentType = 'application/json') {
  return new Promise((resolve, reject) => {
    const bodyStr = bodyObj ? JSON.stringify(bodyObj) : null;
    const req = https.request(
      {
        hostname: '127.0.0.1',
        port: 6443,
        path: apiPath,
        method,
        ca: caPem,
        headers: {
          Authorization: 'Bearer ' + ADMIN_TOKEN,
          Accept: 'application/json',
          ...(bodyStr ? { 'Content-Type': contentType, 'Content-Length': Buffer.byteLength(bodyStr) } : {}),
        },
      },
      (res) => {
        let data = '';
        res.on('data', (c) => (data += c));
        res.on('end', () => resolve({ status: res.statusCode, body: data }));
      }
    );
    req.on('error', reject);
    if (bodyStr) req.write(bodyStr);
    req.end();
  });
}

async function ssaApply(apiPath, obj, caPem) {
  const res = await k8sRequest(
    'PATCH',
    apiPath + '?fieldManager=kubeguard-bootstrap&force=true',
    obj,
    caPem,
    'application/apply-patch+yaml'
  );
  if (res.status < 200 || res.status >= 300) {
    throw new Error('SSA apply failed ' + apiPath + ' (' + res.status + '): ' + res.body);
  }
  return res;
}

function spawnDetached(name, bin, args, extraEnv = {}) {
  const out = fs.openSync(path.join(LOG_DIR, name + '.log'), 'a');
  const child = spawn(bin, args, {
    detached: true,
    stdio: ['ignore', out, out],
    env: { ...process.env, ...extraEnv },
  });
  child.unref();
  fs.writeFileSync(path.join(PID_DIR, name + '.pid'), String(child.pid));
  return child.pid;
}

function writeKubeconfig(dest, caB64, token) {
  const yaml = [
    'apiVersion: v1',
    'kind: Config',
    'clusters:',
    '- name: local',
    '  cluster:',
    '    server: https://127.0.0.1:6443',
    '    certificate-authority-data: ' + caB64,
    'users:',
    '- name: admin',
    '  user:',
    '    token: ' + token,
    'contexts:',
    '- name: local',
    '  context:',
    '    cluster: local',
    '    user: admin',
    'current-context: local',
    '',
  ].join('\n');
  fs.writeFileSync(dest, yaml, { mode: 0o600 });
}

function writeKwokStages(dest) {
  const stages = [
    'kind: Stage',
    'apiVersion: kwok.x-k8s.io/v1alpha1',
    'metadata:',
    '  name: node-initialize',
    'spec:',
    '  resourceRef:',
    '    apiGroup: v1',
    '    kind: Node',
    '  selector:',
    '    matchExpressions:',
    '      - key: ".status.conditions.[] | select( .type == \\"Ready\\" ) | .status"',
    '        operator: NotIn',
    '        values: ["True"]',
    '  next:',
    '    statusTemplate: |',
    '      conditions:',
    '      - lastHeartbeatTime: {{ Now | Quote }}',
    '        lastTransitionTime: {{ Now | Quote }}',
    '        message: kubelet is posting ready status (kwok simulated on Cloudflare Containers)',
    '        reason: KubeletReady',
    '        status: "True"',
    '        type: Ready',
    '      phase: Running',
    '---',
    'kind: Stage',
    'apiVersion: kwok.x-k8s.io/v1alpha1',
    'metadata:',
    '  name: pod-ready',
    'spec:',
    '  resourceRef:',
    '    apiGroup: v1',
    '    kind: Pod',
    '  selector:',
    '    matchExpressions:',
    '      - key: ".metadata.deletionTimestamp"',
    '        operator: DoesNotExist',
    '      - key: ".spec.nodeName"',
    '        operator: Exists',
    '      - key: ".status.phase"',
    '        operator: NotIn',
    '        values: ["Running"]',
    '  delay:',
    '    durationMilliseconds: 200',
    '  next:',
    '    statusTemplate: |',
    '      {{ $now := Now }}',
    '      conditions:',
    '      - lastTransitionTime: {{ $now | Quote }}',
    '        status: "True"',
    '        type: Initialized',
    '      - lastTransitionTime: {{ $now | Quote }}',
    '        status: "True"',
    '        type: Ready',
    '      - lastTransitionTime: {{ $now | Quote }}',
    '        status: "True"',
    '        type: ContainersReady',
    '      - lastTransitionTime: {{ $now | Quote }}',
    '        status: "True"',
    '        type: PodScheduled',
    '      containerStatuses:',
    '      {{ range .spec.containers }}',
    '      - image: {{ .image | Quote }}',
    '        name: {{ .name | Quote }}',
    '        ready: true',
    '        restartCount: 0',
    '        started: true',
    '        state:',
    '          running:',
    '            startedAt: {{ $now | Quote }}',
    '      {{ end }}',
    '      hostIP: 10.244.0.1',
    '      podIP: 10.244.1.10',
    '      phase: Running',
    '      startTime: {{ $now | Quote }}',
    '---',
    'kind: Stage',
    'apiVersion: kwok.x-k8s.io/v1alpha1',
    'metadata:',
    '  name: pod-delete',
    'spec:',
    '  resourceRef:',
    '    apiGroup: v1',
    '    kind: Pod',
    '  selector:',
    '    matchExpressions:',
    '      - key: ".metadata.deletionTimestamp"',
    '        operator: Exists',
    '  next:',
    '    finalizers:',
    '      empty: true',
    '    delete: true',
    '',
  ].join('\n');
  fs.writeFileSync(dest, stages);
}

(async () => {
  const t0 = Date.now();
  if (ACTION === 'quiesce') {
    await stopAllDaemons();
    execFileSync('sync');
    console.log(JSON.stringify({ quiesced: true, elapsedMs: Date.now() - t0 }));
    return;
  }

  if (!ADMIN_TOKEN) {
    throw new Error('K8S_ADMIN_TOKEN missing');
  }

  const managerBin = path.join(BIN_DIR, 'kubeguard-manager');
  const etcdBin = path.join(BIN_DIR, 'etcd');
  const apiserverBin = path.join(BIN_DIR, 'kube-apiserver');
  const controllerMgrBin = path.join(BIN_DIR, 'kube-controller-manager');
  const schedulerBin = path.join(BIN_DIR, 'kube-scheduler');
  const kwokBin = path.join(BIN_DIR, 'kwok');

  if (!fs.existsSync(managerBin)) {
    throw new Error('kubeguard-manager binary not uploaded yet');
  }

  if (ACTION === 'bootstrap') {
    if (!fs.existsSync(etcdBin)) {
      const tgz = '/tmp/etcd.tar.gz';
      await downloadFile(
        'https://github.com/etcd-io/etcd/releases/download/' + ETCD_VER + '/etcd-' + ETCD_VER + '-linux-amd64.tar.gz',
        tgz
      );
      execFileSync('tar', ['-xzf', tgz, '-C', '/tmp']);
      fs.copyFileSync('/tmp/etcd-' + ETCD_VER + '-linux-amd64/etcd', etcdBin);
      fs.chmodSync(etcdBin, 0o755);
      fs.rmSync(tgz, { force: true });
      fs.rmSync('/tmp/etcd-' + ETCD_VER + '-linux-amd64', { recursive: true, force: true });
    }
    const downloads = [
      [apiserverBin, 'https://dl.k8s.io/release/' + K8S_VER + '/bin/linux/amd64/kube-apiserver'],
      [controllerMgrBin, 'https://dl.k8s.io/release/' + K8S_VER + '/bin/linux/amd64/kube-controller-manager'],
      [schedulerBin, 'https://dl.k8s.io/release/' + K8S_VER + '/bin/linux/amd64/kube-scheduler'],
      [kwokBin, 'https://github.com/kubernetes-sigs/kwok/releases/download/' + KWOK_VER + '/kwok-linux-amd64'],
    ];
    await Promise.all(
      downloads.map(async ([dest, url]) => {
        if (!fs.existsSync(dest)) {
          await downloadFile(url, dest);
          fs.chmodSync(dest, 0o755);
        }
      })
    );
  }

  if (!fs.existsSync(path.join(CERT_DIR, 'ca.crt'))) {
    execFileSync(managerBin, ['--gen-certs-dir', CERT_DIR], { stdio: 'inherit' });
  }

  const caPem = fs.readFileSync(path.join(CERT_DIR, 'ca.crt'), 'utf8');
  const caB64 = Buffer.from(caPem).toString('base64');

  // Dual-tier token auth: admin (system:masters) + developer (scoped least-privilege RBAC)
  const tokenLines = [ADMIN_TOKEN + ',admin,1,"system:masters"'];
  if (DEV_TOKEN) {
    tokenLines.push(DEV_TOKEN + ',developer,2,"developers"');
  }
  fs.writeFileSync(path.join(DATA_DIR, 'tokens.csv'), tokenLines.join('\n') + '\n', { mode: 0o600 });

  const adminKubeconfig = path.join(DATA_DIR, 'admin.kubeconfig');
  writeKubeconfig(adminKubeconfig, caB64, ADMIN_TOKEN);
  const kwokStagesPath = path.join(DATA_DIR, 'kwok-stages.yaml');
  writeKwokStages(kwokStagesPath);

  await stopAllDaemons();

  // 1. etcd
  const etcdPid = spawnDetached('etcd', etcdBin, [
    '--name=kubeguard-etcd',
    '--data-dir=' + path.join(DATA_DIR, 'etcd'),
    '--listen-client-urls=http://127.0.0.1:2379',
    '--advertise-client-urls=http://127.0.0.1:2379',
    '--listen-peer-urls=http://127.0.0.1:2380',
  ]);
  await waitHttp('http://127.0.0.1:2379/health', 20000);

  // 2. kube-apiserver v1.32.2
  const apiPid = spawnDetached('kube-apiserver', apiserverBin, [
    '--etcd-servers=http://127.0.0.1:2379',
    '--secure-port=6443',
    '--bind-address=0.0.0.0',
    '--advertise-address=127.0.0.1',
    '--service-cluster-ip-range=10.96.0.0/16',
    '--tls-cert-file=' + path.join(CERT_DIR, 'apiserver.crt'),
    '--tls-private-key-file=' + path.join(CERT_DIR, 'apiserver.key'),
    '--client-ca-file=' + path.join(CERT_DIR, 'ca.crt'),
    '--service-account-key-file=' + path.join(CERT_DIR, 'sa.pub'),
    '--service-account-signing-key-file=' + path.join(CERT_DIR, 'sa.key'),
    '--service-account-issuer=https://kubernetes.default.svc',
    '--token-auth-file=' + path.join(DATA_DIR, 'tokens.csv'),
    '--authorization-mode=RBAC',
    '--enable-admission-plugins=NamespaceLifecycle,MutatingAdmissionWebhook,ValidatingAdmissionWebhook',
    '--allow-privileged=false',
  ]);
  await waitHttp('https://127.0.0.1:6443/readyz', 45000, caPem);

  // 3. kube-controller-manager (Deployment -> ReplicaSet -> Pod controller)
  const cmPid = spawnDetached('kube-controller-manager', controllerMgrBin, [
    '--kubeconfig=' + adminKubeconfig,
    '--authentication-kubeconfig=' + adminKubeconfig,
    '--authorization-kubeconfig=' + adminKubeconfig,
    '--leader-elect=false',
    '--controllers=deployment,replicaset,namespace,serviceaccount,garbagecollector',
    '--service-account-private-key-file=' + path.join(CERT_DIR, 'sa.key'),
    '--root-ca-file=' + path.join(CERT_DIR, 'ca.crt'),
    '--bind-address=127.0.0.1',
    '--secure-port=10257',
  ]);

  // 4. kube-scheduler (Real CPU/memory scheduling onto virtual edge nodes)
  const schedPid = spawnDetached('kube-scheduler', schedulerBin, [
    '--kubeconfig=' + adminKubeconfig,
    '--authentication-kubeconfig=' + adminKubeconfig,
    '--authorization-kubeconfig=' + adminKubeconfig,
    '--leader-elect=false',
    '--bind-address=127.0.0.1',
    '--secure-port=10259',
  ]);

  // 5. kwok (Official Kubernetes SIGs virtual node/pod lifecycle controller)
  const kwokPid = spawnDetached('kwok', kwokBin, [
    '--kubeconfig=' + adminKubeconfig,
    '--manage-all-nodes=true',
    '--config=' + kwokStagesPath,
    '--cidr=10.244.0.0/16',
    '--node-ip=10.244.0.1',
  ]);

  // 6. kubeguard-manager (/mutate + /validate webhooks + SSA drift reconciler + :8080 bridge)
  const mgrPid = spawnDetached(
    'kubeguard-manager',
    managerBin,
    [
      '--addr=127.0.0.1:8443',
      '--tls-cert=' + path.join(CERT_DIR, 'webhook.crt'),
      '--tls-key=' + path.join(CERT_DIR, 'webhook.key'),
      '--k8s-ca=' + path.join(CERT_DIR, 'ca.crt'),
      '--proxy-addr=0.0.0.0:8080',
      '--sync-interval=2s',
    ],
    {
      KUBE_API_URL: 'https://127.0.0.1:6443',
      KUBE_BEARER_TOKEN: ADMIN_TOKEN,
    }
  );
  await waitHttp('http://127.0.0.1:8080/_kubeguard/healthz', 15000);

  if (ACTION === 'bootstrap') {
    // Register MutatingWebhookConfiguration
    await ssaApply(
      '/apis/admissionregistration.k8s.io/v1/mutatingwebhookconfigurations/kubeguard-resource-policy',
      {
        apiVersion: 'admissionregistration.k8s.io/v1',
        kind: 'MutatingWebhookConfiguration',
        metadata: { name: 'kubeguard-resource-policy' },
        webhooks: [
          {
            name: 'mutate.policy.timtech4u.dev',
            admissionReviewVersions: ['v1'],
            sideEffects: 'None',
            timeoutSeconds: 5,
            failurePolicy: 'Fail',
            reinvocationPolicy: 'IfNeeded',
            namespaceSelector: {
              matchExpressions: [
                { key: 'kubernetes.io/metadata.name', operator: 'NotIn', values: ['kube-system', 'kubeguard-system'] },
              ],
            },
            clientConfig: { url: 'https://127.0.0.1:8443/mutate', caBundle: caB64 },
            rules: [
              { apiGroups: ['apps'], apiVersions: ['v1'], operations: ['CREATE', 'UPDATE'], resources: ['deployments'] },
            ],
          },
        ],
      },
      caPem
    );

    // Register ValidatingWebhookConfiguration
    await ssaApply(
      '/apis/admissionregistration.k8s.io/v1/validatingwebhookconfigurations/kubeguard-security-policy',
      {
        apiVersion: 'admissionregistration.k8s.io/v1',
        kind: 'ValidatingWebhookConfiguration',
        metadata: { name: 'kubeguard-security-policy' },
        webhooks: [
          {
            name: 'validate.policy.timtech4u.dev',
            admissionReviewVersions: ['v1'],
            sideEffects: 'None',
            timeoutSeconds: 5,
            failurePolicy: 'Fail',
            namespaceSelector: {
              matchExpressions: [
                { key: 'kubernetes.io/metadata.name', operator: 'NotIn', values: ['kube-system', 'kubeguard-system'] },
              ],
            },
            clientConfig: { url: 'https://127.0.0.1:8443/validate', caBundle: caB64 },
            rules: [
              { apiGroups: ['apps'], apiVersions: ['v1'], operations: ['CREATE', 'UPDATE'], resources: ['deployments'] },
            ],
          },
        ],
      },
      caPem
    );

    // Ensure 'production' namespace exists
    await ssaApply(
      '/api/v1/namespaces/production',
      { apiVersion: 'v1', kind: 'Namespace', metadata: { name: 'production' } },
      caPem
    );

    // Scoped least-privilege RBAC for 'developer' user (can deploy apps in production, CANNOT modify ResourcePolicies or webhooks)
    await ssaApply(
      '/apis/rbac.authorization.k8s.io/v1/namespaces/production/roles/production-developer',
      {
        apiVersion: 'rbac.authorization.k8s.io/v1',
        kind: 'Role',
        metadata: { name: 'production-developer', namespace: 'production' },
        rules: [
          { apiGroups: ['apps'], resources: ['deployments', 'replicasets'], verbs: ['get', 'list', 'watch', 'create', 'update', 'patch', 'delete'] },
          { apiGroups: [''], resources: ['pods', 'events', 'services', 'configmaps'], verbs: ['get', 'list', 'watch', 'delete'] },
          { apiGroups: ['policy.timtech4u.dev'], resources: ['resourcepolicies'], verbs: ['get', 'list', 'watch'] },
        ],
      },
      caPem
    );
    await ssaApply(
      '/apis/rbac.authorization.k8s.io/v1/namespaces/production/rolebindings/production-developer-binding',
      {
        apiVersion: 'rbac.authorization.k8s.io/v1',
        kind: 'RoleBinding',
        metadata: { name: 'production-developer-binding', namespace: 'production' },
        subjects: [{ kind: 'User', name: 'developer', apiGroup: 'rbac.authorization.k8s.io' }],
        roleRef: { kind: 'Role', name: 'production-developer', apiGroup: 'rbac.authorization.k8s.io' },
      },
      caPem
    );
    await ssaApply(
      '/apis/rbac.authorization.k8s.io/v1/clusterroles/node-viewer',
      {
        apiVersion: 'rbac.authorization.k8s.io/v1',
        kind: 'ClusterRole',
        metadata: { name: 'node-viewer' },
        rules: [{ apiGroups: [''], resources: ['nodes', 'namespaces'], verbs: ['get', 'list', 'watch'] }],
      },
      caPem
    );
    await ssaApply(
      '/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/developer-node-viewer',
      {
        apiVersion: 'rbac.authorization.k8s.io/v1',
        kind: 'ClusterRoleBinding',
        metadata: { name: 'developer-node-viewer' },
        subjects: [{ kind: 'User', name: 'developer', apiGroup: 'rbac.authorization.k8s.io' }],
        roleRef: { kind: 'ClusterRole', name: 'node-viewer', apiGroup: 'rbac.authorization.k8s.io' },
      },
      caPem
    );

    // Register 2 kwok-managed virtual worker nodes so kube-scheduler schedules real Pods
    for (const nodeName of ['cf-edge-node-01', 'cf-edge-node-02']) {
      await ssaApply(
        '/api/v1/nodes/' + nodeName,
        {
          apiVersion: 'v1',
          kind: 'Node',
          metadata: {
            name: nodeName,
            annotations: { 'kwok.x-k8s.io/node': 'fake' },
            labels: {
              'kubernetes.io/hostname': nodeName,
              'kubernetes.io/role': 'agent',
              'topology.kubernetes.io/region': 'cloudflare-edge',
              type: 'kwok',
            },
          },
        },
        caPem
      );
      const nowIso = new Date().toISOString();
      await k8sRequest(
        'PATCH',
        '/api/v1/nodes/' + nodeName + '/status',
        {
          status: {
            allocatable: { cpu: '4', memory: '8Gi', pods: '110' },
            capacity: { cpu: '4', memory: '8Gi', pods: '110' },
            nodeInfo: {
              architecture: 'amd64',
              kubeletVersion: K8S_VER + '-kwok',
              operatingSystem: 'linux',
            },
            conditions: [
              {
                type: 'Ready',
                status: 'True',
                lastHeartbeatTime: nowIso,
                lastTransitionTime: nowIso,
                reason: 'KubeletReady',
                message: 'kwok simulated node ready on Cloudflare Containers',
              },
            ],
          },
        },
        caPem,
        'application/merge-patch+json'
      );
      // Clear default admission-injected node.kubernetes.io/not-ready taint once Ready=True
      await k8sRequest(
        'PATCH',
        '/api/v1/nodes/' + nodeName,
        { spec: { taints: [] } },
        caPem,
        'application/merge-patch+json'
      );
    }
  }

  const versionRes = await k8sRequest('GET', '/version', null, caPem);
  console.log(
    JSON.stringify(
      {
        ready: true,
        action: ACTION,
        elapsedMs: Date.now() - t0,
        pids: {
          etcd: etcdPid,
          kubeApiserver: apiPid,
          kubeControllerManager: cmPid,
          kubeScheduler: schedPid,
          kwok: kwokPid,
          kubeguardManager: mgrPid,
        },
        kubernetesVersion: JSON.parse(versionRes.body),
      },
      null,
      2
    )
  );
})().catch((err) => {
  console.error('CONTROL_SCRIPT_ERROR:', err && err.stack ? err.stack : String(err));
  process.exit(1);
});
`;

export class KubeClusterDO extends DurableObject<Env> {
  private wakingPromise?: Promise<void>;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    const container = ctx.container;
    if (container?.running) {
      void ctx.blockConcurrencyWhile(() =>
        container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS),
      );
    }
  }

  private async getLatestSnapshot(): Promise<SnapshotRecord | undefined> {
    return this.ctx.storage.get<SnapshotRecord>("latestSnapshot");
  }

  private async ensureContainerStarted(forceFresh = false): Promise<Container> {
    const container = this.ctx.container;
    if (!container) {
      throw new Error("Container binding not configured on KubeClusterDO");
    }
    if (!container.running) {
      const snap = forceFresh ? undefined : await this.getLatestSnapshot();
      if (snap) {
        container.start({
          containerSnapshot: { id: snap.id },
          instance: "standard-2",
          enableInternet: true,
          entrypoint: ["sleep", "infinity"],
        });
      } else {
        container.start({
          image: "cloudflare/debian-trixie",
          instance: "standard-2",
          enableInternet: true,
          entrypoint: ["sleep", "infinity"],
        });
      }
      await container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS);
    } else {
      await container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS);
    }
    return container;
  }

  private async runControl(container: Container, action: "bootstrap" | "start" | "quiesce") {
    const proc = await container.exec(["node", "-e", CONTROL_SCRIPT], {
      env: {
        ACTION: action,
        K8S_ADMIN_TOKEN: this.env.K8S_ADMIN_TOKEN,
        K8S_DEV_TOKEN: this.env.K8S_DEV_TOKEN || "",
      },
      stderr: "combined",
    });
    const out = await proc.output();
    const text = new TextDecoder().decode(out.stdout);
    return { exitCode: out.exitCode, text };
  }

  // Transparently auto-wake from the latest Durable Object snapshot if the container slept or was destroyed.
  private async ensureClusterAwake(): Promise<Container> {
    const container = this.ctx.container;
    if (!container) {
      throw new Error("Container binding not configured on KubeClusterDO");
    }
    if (container.running) {
      await container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS);
      return container;
    }

    const snap = await this.getLatestSnapshot();
    if (!snap) {
      throw new Error("No checkpoint snapshot yet; run POST /_admin/upload-manager and POST /_admin/bootstrap first.");
    }

    this.wakingPromise ??= (async () => {
      const c = await this.ensureContainerStarted(false);
      const res = await this.runControl(c, "start");
      if (res.exitCode !== 0) {
        throw new Error(`Auto-wake from snapshot ${snap.id} failed: ${res.text}`);
      }
    })().finally(() => {
      this.wakingPromise = undefined;
    });

    await this.wakingPromise;
    return container;
  }

  // Raw TCP passthrough handler for Spectrum Workers (tcp) -> kube-apiserver:6443
  async connect(socket: Socket): Promise<void> {
    const container = await this.ensureClusterAwake();
    const port = container.getTcpPort(APISERVER_TLS_PORT);
    let upstream: Socket | undefined;
    for (let i = 0; i < 30; i++) {
      try {
        const candidate = port.connect(`10.0.0.1:${APISERVER_TLS_PORT}`, {
          allowHalfOpen: true,
        });
        await candidate.opened;
        upstream = candidate;
        break;
      } catch {
        await scheduler.wait(250);
      }
    }
    if (!upstream) {
      await socket.close();
      throw new Error("kube-apiserver TCP port 6443 not ready");
    }
    try {
      await Promise.all([
        socket.readable.pipeTo(upstream.writable),
        upstream.readable.pipeTo(socket.writable),
      ]);
    } finally {
      await Promise.allSettled([socket.close(), upstream.close()]);
    }
  }

  async fetch(request: Request): Promise<Response> {
    const url = new URL(request.url);

    if (url.pathname === "/_admin/upload-manager" && request.method === "POST") {
      if (!request.body) {
        return Response.json({ error: "missing binary body" }, { status: 400 });
      }
      const container = await this.ensureContainerStarted(false);
      const proc = await container.exec(
        [
          "sh",
          "-c",
          "cat > /usr/local/bin/kubeguard-manager.new && chmod +x /usr/local/bin/kubeguard-manager.new && mv -f /usr/local/bin/kubeguard-manager.new /usr/local/bin/kubeguard-manager && ls -lh /usr/local/bin/kubeguard-manager",
        ],
        { stdin: request.body, stderr: "combined" },
      );
      const out = await proc.output();
      return Response.json(
        { ok: out.exitCode === 0, exitCode: out.exitCode, output: new TextDecoder().decode(out.stdout) },
        { status: out.exitCode === 0 ? 200 : 500 },
      );
    }

    if (url.pathname === "/_admin/bootstrap" && request.method === "POST") {
      const container = await this.ensureContainerStarted(false);
      const res = await this.runControl(container, "bootstrap");
      return new Response(res.text, {
        status: res.exitCode === 0 ? 200 : 500,
        headers: { "content-type": "application/json" },
      });
    }

    // Crash-consistent etcd flush -> Cloudflare Container Snapshot -> saved in Durable Object SQLite -> fast restart
    if (url.pathname === "/_admin/checkpoint" && request.method === "POST") {
      const container = this.ctx.container;
      if (!container?.running) {
        return Response.json({ error: "Container is not running" }, { status: 409 });
      }
      const t0 = Date.now();
      const q = await this.runControl(container, "quiesce");
      if (q.exitCode !== 0) {
        return Response.json({ error: "Quiesce failed", detail: q.text }, { status: 500 });
      }
      const snapName = `kubeguard-etcd-${Date.now()}`;
      const snap = await container.snapshotContainer({ name: snapName });
      const record: SnapshotRecord = {
        id: snap.id,
        name: snapName,
        size: snap.size,
        createdAt: new Date().toISOString(),
      };
      await this.ctx.storage.put("latestSnapshot", record);

      const restarted = await this.runControl(container, "start");
      return Response.json(
        {
          checkpointed: true,
          elapsedMs: Date.now() - t0,
          snapshot: record,
          restartedOk: restarted.exitCode === 0,
        },
        { status: restarted.exitCode === 0 ? 200 : 500 },
      );
    }

    if (url.pathname === "/_admin/status" && request.method === "GET") {
      const container = this.ctx.container;
      const snap = await this.getLatestSnapshot();
      if (!container?.running) {
        return Response.json({ running: false, latestSnapshot: snap ?? null });
      }
      const proc = await container.exec(
        [
          "sh",
          "-c",
          "for f in /var/lib/k8s/pids/*.pid; do [ -f \"$f\" ] && echo \"$(basename $f): $(cat $f)\"; done; echo '---MANAGER LOG---'; tail -n 15 /var/lib/k8s/logs/kubeguard-manager.log 2>/dev/null || true",
        ],
        { stderr: "combined" },
      );
      const out = await proc.output();
      return Response.json({
        running: true,
        latestSnapshot: snap ?? null,
        output: new TextDecoder().decode(out.stdout),
      });
    }

    if (url.pathname === "/_admin/stop" && request.method === "POST") {
      const container = this.ctx.container;
      if (container?.running) {
        await container.destroy();
      }
      return Response.json({
        stopped: true,
        snapshotPreserved: (await this.getLatestSnapshot()) ?? null,
      });
    }

    // Standard Kubernetes API request -> auto-wake from Durable Object snapshot if asleep!
    let container: Container;
    try {
      container = await this.ensureClusterAwake();
    } catch (err) {
      return Response.json(
        { error: err instanceof Error ? err.message : String(err) },
        { status: 503 },
      );
    }

    const targetUrl = new URL(request.url);
    targetUrl.protocol = "http:";
    targetUrl.host = "container";
    const forwarded = new Request(targetUrl, request);
    forwarded.headers.delete("host");
    return container.getTcpPort(API_BRIDGE_PORT).fetch(forwarded);
  }
}

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);
    if (url.pathname === "/_health") {
      return Response.json({
        ok: true,
        service: "kubeguard-k8s",
        kubernetesVersion: "v1.32.2",
        features: [
          "cloudflare-containers",
          "durable-object-snapshot-persistence",
          "auto-wake",
          "mutating-and-validating-webhooks",
          "ssa-drift-reconciler",
          "kwok-virtual-nodes",
          "scoped-rbac",
          "inbound-tcp-connect-handler",
        ],
      });
    }

    const role = authenticate(request, env);
    if (!role) {
      return Response.json({ error: "unauthorized" }, { status: 401 });
    }
    if (url.pathname.startsWith("/_admin/") && role !== "admin") {
      return Response.json({ error: "forbidden: admin token required" }, { status: 403 });
    }

    const stub = env.KUBE_CLUSTER.getByName(INSTANCE_NAME);
    return stub.fetch(request);
  },

  // Cloudflare Workers Inbound TCP handler (Spectrum Workers (tcp) -> port 6443 mTLS passthrough)
  async connect(socket: Socket, env: Env): Promise<void> {
    const stub = env.KUBE_CLUSTER.getByName(INSTANCE_NAME);
    const doSocket = stub.connect(`kube-cluster:${APISERVER_TLS_PORT}`, {
      allowHalfOpen: true,
    });
    try {
      await doSocket.opened;
      await Promise.all([
        socket.readable.pipeTo(doSocket.writable),
        doSocket.readable.pipeTo(socket.writable),
      ]);
    } finally {
      await Promise.allSettled([socket.close(), doSocket.close()]);
    }
  },
} satisfies ExportedHandler<Env>;
