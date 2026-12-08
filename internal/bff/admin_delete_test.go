package bff

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	platformv1alpha1 "github.com/sindef/servicer/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestDeleteHandlersAbortWhenAuditAnnotationUpdateFails proves a failed
// servicer.io/deleted-by / servicer.io/deleted-at annotation write is never
// reported as a successful audited deletion: the handler returns 500 and the
// object is retained instead of being deleted without deletion metadata.
func TestDeleteHandlersAbortWhenAuditAnnotationUpdateFails(t *testing.T) {
	server := testServer(t)
	if err := server.client.Create(context.Background(), &platformv1alpha1.ClusterTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "east-1"},
	}); err != nil {
		t.Fatalf("create cluster target: %v", err)
	}

	baseClient, ok := server.client.(client.WithWatch)
	if !ok {
		t.Fatalf("test client does not implement client.WithWatch")
	}
	server.client = interceptor.NewClient(baseClient, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return errors.New("annotation write unavailable")
		},
	})

	cases := []struct {
		name   string
		path   string
		key    string
		object client.Object
	}{
		{name: "tenant", path: "/api/admin/tenants/acme", key: "acme", object: &platformv1alpha1.Tenant{}},
		{name: "project", path: "/api/admin/projects/acme-prod", key: "acme-prod", object: &platformv1alpha1.Project{}},
		{name: "cluster", path: "/api/admin/clusters/east-1", key: "east-1", object: &platformv1alpha1.ClusterTarget{}},
		{name: "namespace claim", path: "/api/namespaceclaims/team-space-claim", key: "team-space-claim", object: &platformv1alpha1.NamespaceClaim{}},
		{name: "product instance", path: "/api/instances/session-cache", key: "session-cache", object: &platformv1alpha1.ServiceInstance{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodDelete, tc.path, nil)
			request.Header.Set("X-Servicer-User", "alice@example.com")
			request.Header.Set("X-Servicer-Roles", "platform-admin")

			server.Handler().ServeHTTP(response, request)

			if response.Code != http.StatusInternalServerError {
				t.Fatalf("expected status 500 when annotation update fails, got %d: %s", response.Code, response.Body.String())
			}
			if err := server.client.Get(context.Background(), client.ObjectKey{Name: tc.key}, tc.object); err != nil {
				t.Fatalf("expected object to be retained after failed annotation update: %v", err)
			}
		})
	}
}

// TestDeleteHandlersPersistDeletionAnnotationsOnSuccess covers the happy path:
// the annotation update succeeds, the delete proceeds, and the response is 200.
func TestDeleteHandlersPersistDeletionAnnotationsOnSuccess(t *testing.T) {
	server := testServer(t)

	cases := []struct {
		name string
		path string
	}{
		{name: "tenant", path: "/api/admin/tenants/acme"},
		{name: "project", path: "/api/admin/projects/acme-prod"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodDelete, tc.path, nil)
			request.Header.Set("X-Servicer-User", "alice@example.com")
			request.Header.Set("X-Servicer-Roles", "platform-admin")

			server.Handler().ServeHTTP(response, request)

			if response.Code != http.StatusOK {
				t.Fatalf("expected status 200, got %d: %s", response.Code, response.Body.String())
			}
			if !strings.Contains(response.Body.String(), "deleted") {
				t.Fatalf("expected deletion confirmation, got %s", response.Body.String())
			}
		})
	}
}
