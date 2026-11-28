package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
	"github.com/Timtech4u/kubeguard-runtime/internal/controller"
	"github.com/Timtech4u/kubeguard-runtime/internal/webhook"
)

func main() {
	addr := flag.String("addr", ":8443", "Webhook/health listen address")
	tlsCert := flag.String("tls-cert", "", "Path to TLS certificate (optional for local HTTP dev)")
	tlsKey := flag.String("tls-key", "", "Path to TLS key (optional for local HTTP dev)")
	policyFile := flag.String("policy-file", "", "Optional JSON file containing initial ResourcePolicies")
	flag.Parse()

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

	handler := webhook.NewMutatingHandler(store)
	reconciler := &controller.Reconciler{
		Client: &controller.ApplyPatchClient{
			BaseURL: os.Getenv("KUBE_API_URL"),
		},
	}

	mux := http.NewServeMux()
	mux.Handle("/mutate", handler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "# TYPE kubeguard_admissions_total counter\nkubeguard_admissions_total %d\n", handler.AdmissionsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_mutations_total counter\nkubeguard_mutations_total %d\n", handler.MutationsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_reconciliations_total counter\nkubeguard_reconciliations_total %d\n", reconciler.ReconciliationsTotal.Load())
		fmt.Fprintf(w, "# TYPE kubeguard_drift_corrections_total counter\nkubeguard_drift_corrections_total %d\n", reconciler.DriftCorrections.Load())
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("kubeguard-runtime listening on %s", *addr)
		var err error
		if *tlsCert != "" && *tlsKey != "" {
			err = srv.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Println("received shutdown signal; draining active admission requests...")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("graceful shutdown error: %v", err)
	}
	log.Println("kubeguard-runtime exited cleanly")
}
