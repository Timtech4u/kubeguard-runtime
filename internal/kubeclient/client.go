package kubeclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Timtech4u/kubeguard-runtime/api/v1alpha1"
	"github.com/Timtech4u/kubeguard-runtime/internal/webhook"
)

const (
	serviceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	serviceAccountCAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// Client is a zero-dependency Kubernetes API client supporting both in-cluster
// ServiceAccount auth and explicit URL/token configuration for local tests.
type Client struct {
	BaseURL     string
	BearerToken string
	HTTPClient  *http.Client
}

// NewInCluster builds a Client from standard Kubernetes pod environment variables
// and mounted ServiceAccount credentials.
func NewInCluster() (*Client, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("KUBERNETES_SERVICE_HOST/PORT not set (not running in-cluster)")
	}
	tokenBytes, err := os.ReadFile(serviceAccountTokenPath)
	if err != nil {
		return nil, fmt.Errorf("read service account token: %w", err)
	}
	caBytes, err := os.ReadFile(serviceAccountCAPath)
	if err != nil {
		return nil, fmt.Errorf("read service account CA cert: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		return nil, fmt.Errorf("parse service account CA cert bundle")
	}

	addr := host
	if strings.Contains(host, ":") {
		addr = "[" + host + "]"
	}

	return &Client{
		BaseURL:     fmt.Sprintf("https://%s:%s", addr, port),
		BearerToken: strings.TrimSpace(string(tokenBytes)),
		HTTPClient: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
					RootCAs:    pool,
				},
			},
		},
	}, nil
}

type resourcePolicyList struct {
	Items []v1alpha1.ResourcePolicy `json:"items"`
}

type deploymentList struct {
	Items []webhook.Deployment `json:"items"`
}

// ListResourcePolicies fetches all ResourcePolicy custom resources cluster-wide.
func (c *Client) ListResourcePolicies(ctx context.Context) ([]*v1alpha1.ResourcePolicy, error) {
	endpoint := fmt.Sprintf("%s/apis/%s/%s/resourcepolicies", strings.TrimRight(c.BaseURL, "/"), v1alpha1.Group, v1alpha1.Version)
	var list resourcePolicyList
	if err := c.doJSON(ctx, http.MethodGet, endpoint, "", nil, &list); err != nil {
		return nil, err
	}
	out := make([]*v1alpha1.ResourcePolicy, len(list.Items))
	for i := range list.Items {
		item := list.Items[i]
		out[i] = &item
	}
	return out, nil
}

// ListDeployments fetches all apps/v1 Deployments cluster-wide.
func (c *Client) ListDeployments(ctx context.Context) ([]*webhook.Deployment, error) {
	endpoint := fmt.Sprintf("%s/apis/apps/v1/deployments", strings.TrimRight(c.BaseURL, "/"))
	var list deploymentList
	if err := c.doJSON(ctx, http.MethodGet, endpoint, "", nil, &list); err != nil {
		return nil, err
	}
	out := make([]*webhook.Deployment, len(list.Items))
	for i := range list.Items {
		item := list.Items[i]
		out[i] = &item
	}
	return out, nil
}

// PatchResourcePolicyStatus updates the /status subresource of a ResourcePolicy.
func (c *Client) PatchResourcePolicyStatus(ctx context.Context, namespace, name string, status v1alpha1.ResourcePolicyStatus) error {
	endpoint := fmt.Sprintf(
		"%s/apis/%s/%s/namespaces/%s/resourcepolicies/%s/status",
		strings.TrimRight(c.BaseURL, "/"),
		v1alpha1.Group,
		v1alpha1.Version,
		url.PathEscape(namespace),
		url.PathEscape(name),
	)
	payload := map[string]any{"status": status}
	return c.doJSON(ctx, http.MethodPatch, endpoint, "application/merge-patch+json", payload, nil)
}

func (c *Client) doJSON(ctx context.Context, method, endpoint, contentType string, body any, dst any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.BearerToken)
	}

	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s %s failed (%d): %s", method, endpoint, resp.StatusCode, string(msg))
	}

	if dst != nil {
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			return fmt.Errorf("decode response from %s: %w", endpoint, err)
		}
	}
	return nil
}
