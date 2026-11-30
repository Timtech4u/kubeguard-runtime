package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
	"github.com/Timtech4u/kubeguard-runtime/internal/certs"
	"github.com/Timtech4u/kubeguard-runtime/internal/controller"
	"github.com/Timtech4u/kubeguard-runtime/internal/kubeclient"
	"github.com/Timtech4u/kubeguard-runtime/internal/webhook"
)

func main() {
	addr := flag.String("addr", ":8443", "Webhook/health listen address")
	tlsCert := flag.String("tls-cert", "", "Path to TLS certificate (optional for local HTTP dev)")
	tlsKey := flag.String("tls-key", "", "Path to TLS key (optional for local HTTP dev)")
	policyFile := flag.String("policy-file", "", "Optional JSON file containing initial ResourcePolicies")
	inCluster := flag.Bool("in-cluster", false, "Sync ResourcePolicies and reconcile Deployments against the live Kubernetes API")
	k8sCA := flag.String("k8s-ca", "", "Optional CA cert PEM path for trusting KUBE_API_URL")
	proxyAddr := flag.String("proxy-addr", "", "Optional plain-HTTP reverse proxy address forwarding to KUBE_API_URL (e.g. :8080 for Cloudflare Containers)")
	genCertsDir := flag.String("gen-certs-dir", "", "Generate cluster CA, kube-apiserver, webhook TLS certs, and SA keys into this directory and exit")
	extraDNS := flag.String("extra-dns", "", "Optional extra DNS SAN when using --gen-certs-dir")
	syncInterval := flag.Duration("sync-interval", 5*time.Second, "Controller sync & drift-reconciliation interval")
	flag.Parse()

	if *genCertsDir != "" {
		var sans []string
		if *extraDNS != "" {
			sans = strings.Split(*extraDNS, ",")
		}
		if err := certs.GenerateBundle(*genCertsDir, sans...); err != nil {
			log.Fatalf("generate cert bundle: %v", err)
		}
		log.Printf("generated TLS & SA cert bundle in %s", *genCertsDir)
		return
	}

	store := webhook.NewPolicyStore()
	if *policyFile != "" {
		raw, err := os.ReadFile(*policyFile)
		if err != nil {
			log.Fatalf("load policy file: %v", err)
		}
		var pols []*v1alpha1.ResourcePolicy
		if err := json.Unmarshal(raw, &pols); err != nil {
			log.Fatalf("parse policy file: %v", err)
		}
		for _, p := range pols {
			store.Upsert(p)
		}
		log.Printf("loaded %d ResourcePolicies from %s", len(pols), *policyFile)
	}

	var kclient *kubeclient.Client
	var k8sTransport http.RoundTripper = http.DefaultTransport

	if *inCluster {
		var err error
		kclient, err = kubeclient.NewInCluster()
		if err != nil {
			log.Fatalf("initialize in-cluster Kubernetes client: %v", err)
		}
		k8sTransport = kclient.HTTPClient.Transport
		log.Printf("connected to Kubernetes API at %s", kclient.BaseURL)
	} else if apiURL := os.Getenv("KUBE_API_URL"); apiURL != "" {
		httpClient := &http.Client{Timeout: 15 * time.Second}
		if *k8sCA != "" {
			caRaw, err := os.ReadFile(*k8sCA)
			if err != nil {
				log.Fatalf("read --k8s-ca %s: %v", *k8sCA, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caRaw) {
				log.Fatalf("parse --k8s-ca PEM bundle")
			}
			tr := &http.Transport{
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
					RootCAs:    pool,
				},
			}
			httpClient.Transport = tr
			k8sTransport = tr
		}
		kclient = &kubeclient.Client{
			BaseURL:     apiURL,
			BearerToken: os.Getenv("KUBE_BEARER_TOKEN"),
			HTTPClient:  httpClient,
		}
		log.Printf("connected to Kubernetes API via KUBE_API_URL=%s", apiURL)
	}

	applyClient := &controller.ApplyPatchClient{
		BaseURL:     os.Getenv("KUBE_API_URL"),
		BearerToken: os.Getenv("KUBE_BEARER_TOKEN"),
	}
	if kclient != nil {
		applyClient = &controller.ApplyPatchClient{
			BaseURL:     kclient.BaseURL,
			BearerToken: kclient.BearerToken,
			HTTPClient:  kclient.HTTPClient,
		}
	}

	handler := webhook.NewMutatingHandler(store)
	validator := webhook.NewValidatingHandler(store)
	reconciler := &controller.Reconciler{Client: applyClient}

	loopCtx, cancelLoop := context.WithCancel(context.Background())
	defer cancelLoop()

	if kclient != nil {
		go runControllerLoop(loopCtx, kclient, store, reconciler, *syncInterval)
	}

	metricsHandler := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "# TYPE kubeguard_admissions_total counter\nkubeguard_admissions_total %d\n", handler.AdmissionsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_mutations_total counter\nkubeguard_mutations_total %d\n", handler.MutationsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_validations_total counter\nkubeguard_validations_total %d\n", validator.ValidationsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_validation_denials_total counter\nkubeguard_validation_denials_total %d\n", validator.ValidationDenialsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_reconciliations_total counter\nkubeguard_reconciliations_total %d\n", reconciler.ReconciliationsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_drift_corrections_total counter\nkubeguard_drift_corrections_total %d\n", reconciler.DriftCorrections.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_active_policies gauge\nkubeguard_active_policies %d\n", len(store.List()))
	}

	mux := http.NewServeMux()
	mux.Handle("/mutate", handler)
	mux.Handle("/validate", validator)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})
	mux.HandleFunc("/metrics", metricsHandler)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("kubeguard-runtime webhook listening on %s", *addr)
		var err error
		if *tlsCert != "" && *tlsKey != "" {
			err = srv.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("webhook server error: %v", err)
		}
	}()

	var proxySrv *http.Server
	if *proxyAddr != "" && kclient != nil {
		target, err := url.Parse(kclient.BaseURL)
		if err != nil {
			log.Fatalf("parse KUBE_API_URL for proxy: %v", err)
		}
		rp := httputil.NewSingleHostReverseProxy(target)
		rp.Transport = k8sTransport
		rp.FlushInterval = -1

		proxyMux := http.NewServeMux()
		proxyMux.HandleFunc("/_kubeguard/healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
		})
		proxyMux.HandleFunc("/_kubeguard/metrics", metricsHandler)
		proxyMux.Handle("/", rp)

		proxySrv = &http.Server{
			Addr:              *proxyAddr,
			Handler:           proxyMux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("kubeguard-runtime API bridge proxy listening on %s -> %s", *proxyAddr, kclient.BaseURL)
			if err := proxySrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("proxy server error: %v", err)
			}
		}()
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Println("received shutdown signal; stopping controller loop and draining active requests...")
	cancelLoop()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if proxySrv != nil {
		_ = proxySrv.Shutdown(ctx)
	}
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("graceful shutdown error: %v", err)
	}
	log.Println("kubeguard-runtime exited cleanly")
}

func runControllerLoop(ctx context.Context, kc *kubeclient.Client, store *webhook.PolicyStore, rec *controller.Reconciler, interval time.Duration) {
	syncOnce := func() {
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		pols, err := kc.ListResourcePolicies(reqCtx)
		if err != nil {
			log.Printf("sync policies error: %v", err)
			return
		}
		store.ReplaceAll(pols)

		if len(pols) == 0 {
			return
		}

		deploys, err := kc.ListDeployments(reqCtx)
		if err != nil {
			log.Printf("list deployments error: %v", err)
			return
		}

		now := time.Now().UTC()
		for _, pol := range pols {
			matched := 0
			for _, d := range deploys {
				if d.Metadata.Namespace == "kube-system" || d.Metadata.Namespace == "kubeguard-system" {
					continue
				}
				if !pol.Matches(d.Metadata.Namespace, d.Metadata.Labels) {
					continue
				}
				matched++
				applied, err := rec.ReconcileDeployment(reqCtx, d, pol)
				if err != nil {
					log.Printf("reconcile %s/%s against policy %s/%s failed: %v",
						d.Metadata.Namespace, d.Metadata.Name, pol.Metadata.Namespace, pol.Metadata.Name, err)
					continue
				}
				if applied {
					log.Printf("SSA drift correction applied to %s/%s by policy %s/%s",
						d.Metadata.Namespace, d.Metadata.Name, pol.Metadata.Namespace, pol.Metadata.Name)
				}
			}
			if pol.Metadata.Namespace != "" && pol.Metadata.Name != "" {
				if err := kc.PatchResourcePolicyStatus(reqCtx, pol.Metadata.Namespace, pol.Metadata.Name, v1alpha1.ResourcePolicyStatus{
					EnforcedWorkloads: matched,
					LastReconciledAt:  now,
				}); err != nil {
					log.Printf("update status for policy %s/%s failed: %v", pol.Metadata.Namespace, pol.Metadata.Name, err)
				}
			}
		}
	}

	syncOnce()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncOnce()
		}
	}
}
