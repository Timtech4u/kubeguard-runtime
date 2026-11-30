import { DurableObject } from "cloudflare:workers";

interface Env {
  KUBE_CLUSTER: DurableObjectNamespace<KubeClusterDO>;
  K8S_ADMIN_TOKEN: string;
}

const INSTANCE_NAME = "kubeguard-primary";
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

function isAuthorized(request: Request, env: Env): boolean {
  const expected = env.K8S_ADMIN_TOKEN;
  if (!expected) return false;
  const header = request.headers.get("authorization") || "";
  if (!header.toLowerCase().startsWith("bearer ")) return false;
  const provided = header.slice(7).trim();
  return timingSafeEqual(provided, expected);
}

// Node.js script executed inside cloudflare/debian-trixie to bootstrap:
// 1. etcd (127.0.0.1:2379)
// 2. upstream kube-apiserver (0.0.0.0:6443, real CRDs + MutatingAdmissionWebhook + SSA)
// 3. kubeguard-manager (127.0.0.1:8443 webhook + live SSA controller + 0.0.0.0:8080 API bridge)
// 4. MutatingWebhookConfiguration pointing at https://127.0.0.1:8443/mutate with real CA bundle
const BOOTSTRAP_SCRIPT = String.raw`
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync, spawn } = require('node:child_process');
const https = require('node:https');
const http = require('node:http');

const ETCD_VER = 'v3.5.17';
const K8S_VER = 'v1.31.4';
const BIN_DIR = '/usr/local/bin';
const DATA_DIR = '/var/lib/k8s';
const CERT_DIR = path.join(DATA_DIR, 'certs');
const LOG_DIR = path.join(DATA_DIR, 'logs');
const TOKEN = process.env.K8S_ADMIN_TOKEN;

if (!TOKEN) {
  console.error('K8S_ADMIN_TOKEN missing');
  process.exit(1);
}

fs.mkdirSync(CERT_DIR, { recursive: true });
fs.mkdirSync(LOG_DIR, { recursive: true });
fs.mkdirSync(path.join(DATA_DIR, 'etcd'), { recursive: true });

async function downloadFile(url, dest) {
  const res = await fetch(url, { redirect: 'follow' });
  if (!res.ok) throw new Error('Download failed ' + res.status + ' for ' + url);
  const buf = Buffer.from(await res.arrayBuffer());
  fs.writeFileSync(dest, buf);
}

function waitHttp(url, timeoutMs, caPem) {
  const start = Date.now();
  return new Promise((resolve, reject) => {
    const tick = () => {
      const mod = url.startsWith('https:') ? https : http;
      const opts = {
        headers: { Authorization: 'Bearer ' + TOKEN },
        timeout: 2000,
      };
      if (caPem) opts.ca = caPem;
      const req = mod.get(url, opts, (res) => {
        let data = '';
        res.on('data', (c) => (data += c));
        res.on('end', () => {
          if (res.statusCode >= 200 && res.statusCode < 300) {
            resolve(data);
          } else if (Date.now() - start > timeoutMs) {
            reject(new Error('Timeout waiting for ' + url + ' last status ' + res.statusCode + ': ' + data));
          } else {
            setTimeout(tick, 400);
          }
        });
      });
      req.on('error', (err) => {
        if (Date.now() - start > timeoutMs) {
          reject(new Error('Timeout waiting for ' + url + ': ' + err.message));
        } else {
          setTimeout(tick, 400);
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
          Authorization: 'Bearer ' + TOKEN,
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

function spawnDetached(bin, args, logFile, extraEnv = {}) {
  const out = fs.openSync(logFile, 'a');
  const child = spawn(bin, args, {
    detached: true,
    stdio: ['ignore', out, out],
    env: { ...process.env, ...extraEnv },
  });
  child.unref();
  return child.pid;
}

(async () => {
  const t0 = Date.now();
  const managerBin = path.join(BIN_DIR, 'kubeguard-manager');
  if (!fs.existsSync(managerBin)) {
    throw new Error('kubeguard-manager binary not uploaded yet');
  }

  // 1. Download etcd & kube-apiserver if not already present
  const etcdBin = path.join(BIN_DIR, 'etcd');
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

  const apiserverBin = path.join(BIN_DIR, 'kube-apiserver');
  if (!fs.existsSync(apiserverBin)) {
    await downloadFile(
      'https://dl.k8s.io/release/' + K8S_VER + '/bin/linux/amd64/kube-apiserver',
      apiserverBin
    );
    fs.chmodSync(apiserverBin, 0o755);
  }

  // 2. Generate cluster CA, apiserver TLS, webhook TLS, and SA signing keys (pure Go)
  if (!fs.existsSync(path.join(CERT_DIR, 'ca.crt'))) {
    execFileSync(managerBin, ['--gen-certs-dir', CERT_DIR], { stdio: 'inherit' });
  }

  const caPem = fs.readFileSync(path.join(CERT_DIR, 'ca.crt'), 'utf8');
  const caB64 = Buffer.from(caPem).toString('base64');

  // 3. Token auth file for admin Bearer token
  fs.writeFileSync(path.join(DATA_DIR, 'tokens.csv'), TOKEN + ',admin,1,"system:masters"\n', { mode: 0o600 });

  // Stop any previous daemons cleanly using saved PID files (debian-slim has no pkill)
  const pidDir = path.join(DATA_DIR, 'pids');
  fs.mkdirSync(pidDir, { recursive: true });
  for (const name of ['kubeguard-manager', 'kube-apiserver', 'etcd']) {
    const pf = path.join(pidDir, name + '.pid');
    if (fs.existsSync(pf)) {
      const oldPid = parseInt(fs.readFileSync(pf, 'utf8').trim(), 10);
      if (oldPid > 1) {
        try { process.kill(oldPid, 'SIGTERM'); } catch {}
      }
      fs.rmSync(pf, { force: true });
    }
  }
  await new Promise((r) => setTimeout(r, 800));

  // 4. Launch etcd
  const etcdPid = spawnDetached(
    etcdBin,
    [
      '--name=kubeguard-etcd',
      '--data-dir=' + path.join(DATA_DIR, 'etcd'),
      '--listen-client-urls=http://127.0.0.1:2379',
      '--advertise-client-urls=http://127.0.0.1:2379',
      '--listen-peer-urls=http://127.0.0.1:2380',
    ],
    path.join(LOG_DIR, 'etcd.log')
  );
  fs.writeFileSync(path.join(pidDir, 'etcd.pid'), String(etcdPid));
  await waitHttp('http://127.0.0.1:2379/health', 20000);

  // 5. Launch real upstream kube-apiserver
  const apiPid = spawnDetached(
    apiserverBin,
    [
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
    ],
    path.join(LOG_DIR, 'kube-apiserver.log')
  );
  fs.writeFileSync(path.join(pidDir, 'kube-apiserver.pid'), String(apiPid));
  await waitHttp('https://127.0.0.1:6443/readyz', 45000, caPem);

  // 6. Launch kubeguard-manager (webhook on :8443 + SSA controller + HTTP->HTTPS API bridge on :8080)
  const mgrPid = spawnDetached(
    managerBin,
    [
      '--addr=127.0.0.1:8443',
      '--tls-cert=' + path.join(CERT_DIR, 'webhook.crt'),
      '--tls-key=' + path.join(CERT_DIR, 'webhook.key'),
      '--k8s-ca=' + path.join(CERT_DIR, 'ca.crt'),
      '--proxy-addr=0.0.0.0:8080',
      '--sync-interval=2s',
    ],
    path.join(LOG_DIR, 'kubeguard-manager.log'),
    {
      KUBE_API_URL: 'https://127.0.0.1:6443',
      KUBE_BEARER_TOKEN: TOKEN,
    }
  );
  fs.writeFileSync(path.join(pidDir, 'kubeguard-manager.pid'), String(mgrPid));
  await waitHttp('http://127.0.0.1:8080/_kubeguard/healthz', 15000);

  // 7. Register MutatingWebhookConfiguration pointing at https://127.0.0.1:8443/mutate
  const mwc = {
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
        clientConfig: {
          url: 'https://127.0.0.1:8443/mutate',
          caBundle: caB64,
        },
        rules: [
          { apiGroups: ['apps'], apiVersions: ['v1'], operations: ['CREATE', 'UPDATE'], resources: ['deployments'] },
        ],
      },
    ],
  };

  let whRes = await k8sRequest(
    'PATCH',
    '/apis/admissionregistration.k8s.io/v1/mutatingwebhookconfigurations/kubeguard-resource-policy?fieldManager=kubeguard-bootstrap&force=true',
    mwc,
    caPem,
    'application/apply-patch+yaml'
  );
  if (whRes.status < 200 || whRes.status >= 300) {
    throw new Error('Failed to register MutatingWebhookConfiguration (' + whRes.status + '): ' + whRes.body);
  }
  const versionRes = await k8sRequest('GET', '/version', null, caPem);

  console.log(JSON.stringify({
    ready: true,
    elapsedMs: Date.now() - t0,
    pids: { etcd: etcdPid, kubeApiserver: apiPid, kubeguardManager: mgrPid },
    webhookStatus: whRes.status,
    kubernetesVersion: JSON.parse(versionRes.body),
  }, null, 2));
})().catch((err) => {
  console.error('BOOTSTRAP_ERROR:', err && err.stack ? err.stack : String(err));
  process.exit(1);
});
`;

export class KubeClusterDO extends DurableObject<Env> {
  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    const container = ctx.container;
    if (container?.running) {
      void ctx.blockConcurrencyWhile(() =>
        container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS),
      );
    }
  }

  private async ensureContainerStarted(): Promise<Container> {
    const container = this.ctx.container;
    if (!container) {
      throw new Error("Container binding not configured on KubeClusterDO");
    }
    if (!container.running) {
      container.start({
        image: "cloudflare/debian-trixie",
        instance: "standard-2",
        enableInternet: true,
        entrypoint: ["sleep", "infinity"],
      });
      await container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS);
    } else {
      await container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS);
    }
    return container;
  }

  // Raw TCP passthrough handler for Spectrum Workers (tcp) -> kube-apiserver:6443
  async connect(socket: Socket): Promise<void> {
    const container = await this.ensureContainerStarted();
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
      const container = await this.ensureContainerStarted();
      const proc = await container.exec(
        [
          "sh",
          "-c",
          "cat > /usr/local/bin/kubeguard-manager.new && chmod +x /usr/local/bin/kubeguard-manager.new && mv -f /usr/local/bin/kubeguard-manager.new /usr/local/bin/kubeguard-manager && ls -lh /usr/local/bin/kubeguard-manager",
        ],
        { stdin: request.body, stderr: "combined" },
      );
      const out = await proc.output();
      const text = new TextDecoder().decode(out.stdout);
      return Response.json(
        { ok: out.exitCode === 0, exitCode: out.exitCode, output: text },
        { status: out.exitCode === 0 ? 200 : 500 },
      );
    }

    if (url.pathname === "/_admin/bootstrap" && request.method === "POST") {
      const container = await this.ensureContainerStarted();
      const proc = await container.exec(["node", "-e", BOOTSTRAP_SCRIPT], {
        env: { K8S_ADMIN_TOKEN: this.env.K8S_ADMIN_TOKEN },
        stderr: "combined",
      });
      const out = await proc.output();
      const text = new TextDecoder().decode(out.stdout);
      return new Response(text, {
        status: out.exitCode === 0 ? 200 : 500,
        headers: { "content-type": "application/json" },
      });
    }

    if (url.pathname === "/_admin/status" && request.method === "GET") {
      const container = this.ctx.container;
      if (!container?.running) {
        return Response.json({ running: false });
      }
      const proc = await container.exec(
        [
          "sh",
          "-c",
          "ps -ef | grep -E 'etcd|kube-apiserver|kubeguard-manager' | grep -v grep || true; echo '---LOGS---'; tail -n 20 /var/lib/k8s/logs/kubeguard-manager.log 2>/dev/null || true",
        ],
        { stderr: "combined" },
      );
      const out = await proc.output();
      return Response.json({
        running: true,
        output: new TextDecoder().decode(out.stdout),
      });
    }

    if (url.pathname === "/_admin/stop" && request.method === "POST") {
      const container = this.ctx.container;
      if (container?.running) {
        await container.destroy();
      }
      return Response.json({ stopped: true });
    }

    // Standard Kubernetes API HTTP proxy -> container port 8080 (loopback bridge -> https://127.0.0.1:6443)
    const container = this.ctx.container;
    if (!container?.running) {
      return Response.json(
        { error: "Cluster container is asleep. Run POST /_admin/bootstrap first." },
        { status: 503 },
      );
    }
    await container.setInactivityTimeout(INACTIVITY_TIMEOUT_MS);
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
        platform: "cloudflare-containers",
        tcpHandlerExported: true,
      });
    }
    if (!isAuthorized(request, env)) {
      return Response.json({ error: "unauthorized" }, { status: 401 });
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
