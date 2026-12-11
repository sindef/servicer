package bff

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"k8s.io/client-go/rest"
)

func TestNamespaceAccessTokenAuthenticatesProxyRequestWithoutTestHeaders(t *testing.T) {
	var upstreamPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"PodList","items":[]}`))
	}))
	defer upstream.Close()

	server := testServerWithConfig(t, &rest.Config{Host: upstream.URL})
	// Production path: real token validation, no demo header shortcut.
	server.auth.allowTestHeaders = false

	const namespacedPath = "/api/kubernetes/namespaces/acme-prod-team-space/api/v1/namespaces/acme-prod-team-space/pods"
	t.Run("namespace access secret token reaches upstream", func(t *testing.T) {
		upstreamPath = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, namespacedPath, nil)
		request.Header.Set("Authorization", "Bearer test-access-token")
		request.Header.Set("User-Agent", "kubectl/v1.29")

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", response.Code, response.Body.String())
		}
		if upstreamPath != "/api/v1/namespaces/acme-prod-team-space/pods" {
			t.Fatalf("expected upstream namespaced pod path, got %q", upstreamPath)
		}
	})

	t.Run("namespace access secret token reaches root discovery", func(t *testing.T) {
		upstreamPath = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/api", nil)
		request.Header.Set("Authorization", "Bearer test-access-token")
		request.Header.Set("User-Agent", "kubectl/v1.29")

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", response.Code, response.Body.String())
		}
		if upstreamPath != "/api" {
			t.Fatalf("expected upstream discovery path, got %q", upstreamPath)
		}
	})

	t.Run("namespace access secret token reaches kubectl discovery endpoints", func(t *testing.T) {
		for _, path := range []string{"/api", "/apis", "/version", "/openapi/v2"} {
			upstreamPath = ""
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.Header.Set("Authorization", "Bearer test-access-token")
			request.Header.Set("User-Agent", "kubectl/v1.29")

			server.Handler().ServeHTTP(response, request)

			if response.Code != http.StatusOK {
				t.Fatalf("expected status 200 for %q, got %d: %s", path, response.Code, response.Body.String())
			}
			if upstreamPath != path {
				t.Fatalf("expected upstream %q for %q, got %q", path, path, upstreamPath)
			}
		}
	})

	t.Run("namespace access secret token reaches version through the namespace prefix", func(t *testing.T) {
		upstreamPath = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/api/kubernetes/namespaces/acme-prod-team-space/version", nil)
		request.Header.Set("Authorization", "Bearer test-access-token")
		request.Header.Set("User-Agent", "kubectl/v1.29")

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", response.Code, response.Body.String())
		}
		if upstreamPath != "/version" {
			t.Fatalf("expected upstream version path, got %q", upstreamPath)
		}
	})

	t.Run("unauthenticated version request does not reach upstream", func(t *testing.T) {
		upstreamPath = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/version", nil)

		server.Handler().ServeHTTP(response, request)

		if response.Code == http.StatusOK {
			t.Fatalf("expected an unauthenticated version request to be refused, got %d", response.Code)
		}
		if upstreamPath != "" {
			t.Fatalf("expected no upstream forward for an unauthenticated request, got %q", upstreamPath)
		}
	})

	t.Run("unrelated token is rejected", func(t *testing.T) {
		upstreamPath = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, namespacedPath, nil)
		request.Header.Set("Authorization", "Bearer unrelated-token")

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusUnauthorized {
			t.Fatalf("expected status 401, got %d: %s", response.Code, response.Body.String())
		}
		if upstreamPath != "" {
			t.Fatalf("expected no upstream forward for an unrelated token, got %q", upstreamPath)
		}
	})

	t.Run("unrelated token does not open non-proxy api routes", func(t *testing.T) {
		upstreamPath = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/api/instances", nil)
		request.Header.Set("Authorization", "Bearer unrelated-token")

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusUnauthorized {
			t.Fatalf("expected status 401, got %d: %s", response.Code, response.Body.String())
		}
		if upstreamPath != "" {
			t.Fatalf("expected no upstream forward, got %q", upstreamPath)
		}
	})
}

func TestNamespaceProxyPathAllowlistIsNamespaceScoped(t *testing.T) {
	const namespace = "acme-prod-team-space"
	allowed := []string{
		"/api",
		"/apis",
		"/version",
		"/api/v1",
		"/apis/apps",
		"/apis/apps/v1",
		"/openapi/v2",
		"/api/v1/namespaces/" + namespace,
		"/api/v1/namespaces/" + namespace + "/pods",
		"/api/v1/namespaces/" + namespace + "/services/session-cache",
		"/apis/apps/v1/namespaces/" + namespace + "/deployments",
		"/apis/apps/v1/namespaces/" + namespace + "/deployments/session-cache",
	}
	for _, path := range allowed {
		if !namespaceProxyPathAllowed(namespace, path) {
			t.Fatalf("expected %q to be allowed for namespace %q", path, namespace)
		}
	}

	denied := []string{
		"/api/v1/pods",
		"/api/v1/namespaces",
		"/api/v1/namespaces/other",
		"/api/v1/namespaces/other/pods",
		"/apis/apps/v1/deployments",
		"/apis/apps/v1/deployments/session-cache",
		"/apis/rbac.authorization.k8s.io/v1/clusterroles",
		"/apis/apps/v1/namespaces/other/deployments",
		"/apis/apps/v1/namespaces/" + namespace + "x/deployments",
		"/apis/apps/v1/namespaces/" + namespace + "/../other/deployments",
		"/apis/apps/v1/namespaces//deployments",
		"/apis/apps/v1/namespaces/" + namespace + "/deployments?fieldSelector=metadata.namespace=other",
		"/openapi/v2/../apis/apps/v1/deployments",
		"apis/apps/v1/deployments",
	}
	for _, path := range denied {
		if namespaceProxyPathAllowed(namespace, path) {
			t.Fatalf("expected %q to be denied for namespace %q", path, namespace)
		}
	}

	if namespaceProxyPathAllowed("", "/api/v1/namespaces/"+namespace+"/pods") {
		t.Fatalf("expected empty namespace to deny namespace-scoped reads")
	}
}

func TestNamespaceProxyRejectsClusterScopedRequests(t *testing.T) {
	forwarded := ""
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"DeploymentList","items":[]}`))
	}))
	defer upstream.Close()

	server := testServerWithConfig(t, &rest.Config{Host: upstream.URL})
	for _, path := range []string{
		"/api/kubernetes/namespaces/acme-prod-team-space/apis/apps/v1/deployments",
		"/api/kubernetes/namespaces/acme-prod-team-space/apis/apps/v1/deployments?fieldSelector=metadata.namespace=rogue-prod-team-space",
		"/api/kubernetes/namespaces/acme-prod-team-space/apis/rbac.authorization.k8s.io/v1/clusterroles",
		"/api/kubernetes/namespaces/acme-prod-team-space/api/v1/pods",
		"/api/kubernetes/namespaces/acme-prod-team-space/api/v1/namespaces",
		"/api/kubernetes/namespaces/acme-prod-team-space/apis/apps/v1/namespaces/rogue-prod-team-space/deployments",
	} {
		forwarded = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer test-access-token")

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusForbidden {
			t.Fatalf("expected status 403 for %q, got %d: %s", path, response.Code, response.Body.String())
		}
		if forwarded != "" {
			t.Fatalf("expected no upstream forward for %q, got %q", path, forwarded)
		}
	}
}

func TestKubernetesRootProxyRejectsClusterScopedRequests(t *testing.T) {
	forwarded := ""
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"DeploymentList","items":[]}`))
	}))
	defer upstream.Close()

	server := testServerWithConfig(t, &rest.Config{Host: upstream.URL})
	for _, path := range []string{
		"/apis/apps/v1/deployments",
		"/apis/apps/v1/deployments?fieldSelector=metadata.namespace=rogue-prod-team-space",
		"/apis/rbac.authorization.k8s.io/v1/clusterroles",
		"/api/v1/pods",
		"/api/v1/namespaces",
	} {
		forwarded = ""
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer test-access-token")
		request.Header.Set("User-Agent", "kubectl/v1.29")

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusForbidden {
			t.Fatalf("expected status 403 for %q, got %d: %s", path, response.Code, response.Body.String())
		}
		if forwarded != "" {
			t.Fatalf("expected no upstream forward for %q, got %q", path, forwarded)
		}
	}
}
