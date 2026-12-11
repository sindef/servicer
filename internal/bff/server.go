package bff

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	platformv1alpha1 "github.com/sindef/servicer/api/v1alpha1"
	"github.com/sindef/servicer/internal/adapters"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var implementedProducts = map[string]struct{}{
	string(adapters.ServiceClassNamespace):  {},
	string(adapters.ServiceClassPostgreSQL): {},
	string(adapters.ServiceClassMySQL):      {},
	string(adapters.ServiceClassValkey):     {},
	string(adapters.ServiceClassNATS):       {},
	string(adapters.ServiceClassK8ssandra):  {},
	string(adapters.ServiceClassYugabyte):   {},
	string(adapters.ServiceClassKubeVirt):   {},
	string(adapters.ServiceClassArgoApp):    {},
}

type Server struct {
	client     client.Client
	kubeHost   string
	kubeClient *http.Client
	auth       *authRuntime
	metrics    *serverMetrics
	auditStore *auditStore
	loginLimit loginLimiter
	mux        *http.ServeMux
	handler    http.Handler
}

func NewServer(client client.Client) (*Server, error) {
	return NewServerWithConfig(client, nil)
}

func NewServerWithConfig(client client.Client, restConfig *rest.Config) (*Server, error) {
	server := &Server{client: client, metrics: newServerMetrics(), auditStore: newAuditStoreFromEnv(client)}
	authRuntime, err := newAuthRuntime(client)
	if err != nil {
		return nil, err
	}
	server.auth = authRuntime
	server.loginLimit, err = newLoginLimiterFromEnv(server.metrics)
	if err != nil {
		return nil, err
	}
	if restConfig != nil {
		if httpClient, err := rest.HTTPClientFor(restConfig); err == nil {
			server.kubeHost = strings.TrimRight(restConfig.Host, "/")
			server.kubeClient = httpClient
		}
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", server.metrics.handler())
	mux.HandleFunc(namespaceProxyPrefix, server.handleKubernetesNamespaceProxy)
	for _, pattern := range kubernetesRootProxyPatterns {
		mux.HandleFunc(pattern, server.handleKubernetesRootProxy)
	}
	server.mux = mux
	mux.HandleFunc("GET /api/healthz", server.handleHealthz)
	mux.HandleFunc("GET /api/auth/config", server.handleAuthConfig)
	mux.HandleFunc("GET /api/auth/session", server.handleAuthSession)
	mux.HandleFunc("GET /api/auth/login", server.handleAuthLogin)
	mux.HandleFunc("POST /api/auth/login", server.handleAuthLogin)
	mux.HandleFunc("GET /api/auth/logout", server.handleAuthLogout)
	mux.HandleFunc("GET /api/auth/callback", server.handleAuthCallback)
	mux.HandleFunc("GET /api/overview", server.handleOverview)
	mux.HandleFunc("GET /api/tenants", server.handleTenants)
	mux.HandleFunc("GET /api/projects", server.handleProjects)
	mux.HandleFunc("GET /api/namespaceclaims", server.handleNamespaceClaims)
	mux.HandleFunc("POST /api/namespaceclaims", server.handleCreateNamespaceClaim)
	mux.HandleFunc("GET /api/namespaceclaims/{name}", server.handleNamespaceClaimDetail)
	mux.HandleFunc("PUT /api/namespaceclaims/{name}", server.handleUpdateNamespaceClaim)
	mux.HandleFunc("DELETE /api/namespaceclaims/{name}", server.handleDeleteNamespaceClaim)
	mux.HandleFunc("GET /api/servicebindings", server.handleServiceBindings)
	mux.HandleFunc("GET /api/virtualmachineclaims", server.handleVirtualMachineClaims)
	mux.HandleFunc("GET /api/catalog", server.handleCatalog)
	mux.HandleFunc("POST /api/requests", server.handleCreateProductRequest)
	mux.HandleFunc("GET /api/instances", server.handleInstances)
	mux.HandleFunc("GET /api/instances/{name}", server.handleInstanceDetail)
	mux.HandleFunc("GET /api/instances/{name}/credentials/{namespace}/{credential}", server.handleCredentialDetail)
	mux.HandleFunc("GET /api/instances/{name}/credentials/{namespace}/{credential}/download", server.handleDownloadCredential)
	mux.HandleFunc("PUT /api/instances/{name}", server.handleUpdateProductRequest)
	mux.HandleFunc("DELETE /api/instances/{name}", server.handleDeleteProductRequest)
	mux.HandleFunc("POST /api/instances/{name}/actions", server.handleSubmitAction)
	mux.HandleFunc("POST /api/actions/{name}/approval", server.handleActionApproval)
	mux.HandleFunc("GET /api/instances/{name}/actions/{action}/kubeconfig", server.handleDownloadNamespaceKubeconfig)
	mux.HandleFunc("GET /api/audit", server.handleAudit)
	mux.HandleFunc("GET /api/admin/clusters", server.handleListClusters)
	mux.HandleFunc("POST /api/admin/clusters", server.handleCreateCluster)
	mux.HandleFunc("PUT /api/admin/clusters/{name}", server.handleUpdateCluster)
	mux.HandleFunc("DELETE /api/admin/clusters/{name}", server.handleDeleteCluster)
	mux.HandleFunc("POST /api/admin/tenants", server.handleCreateTenant)
	mux.HandleFunc("PUT /api/admin/tenants/{name}", server.handleUpdateTenant)
	mux.HandleFunc("DELETE /api/admin/tenants/{name}", server.handleDeleteTenant)
	mux.HandleFunc("POST /api/admin/projects", server.handleCreateProject)
	mux.HandleFunc("PUT /api/admin/projects/{name}", server.handleUpdateProject)
	mux.HandleFunc("DELETE /api/admin/projects/{name}", server.handleDeleteProject)
	mux.HandleFunc("GET /api/admin/serviceclasses", server.handleListServiceClasses)
	mux.HandleFunc("POST /api/admin/serviceclasses", server.handleRegisterServiceClass)
	mux.HandleFunc("PUT /api/admin/serviceclasses/{name}", server.handleUpdateServiceClass)
	mux.HandleFunc("GET /api/admin/auth/providers", server.handleListAuthProviders)
	mux.HandleFunc("POST /api/admin/auth/providers", server.handleCreateAuthProvider)
	mux.HandleFunc("PUT /api/admin/auth/providers/{name}", server.handleUpdateAuthProvider)
	mux.HandleFunc("DELETE /api/admin/auth/providers/{name}", server.handleDeleteAuthProvider)
	mux.HandleFunc("GET /api/admin/auth/users", server.handleListUsers)
	mux.HandleFunc("POST /api/admin/auth/users", server.handleCreateUser)
	mux.HandleFunc("PUT /api/admin/auth/users/{name}", server.handleUpdateUser)
	mux.HandleFunc("DELETE /api/admin/auth/users/{name}", server.handleDeleteUser)
	mux.HandleFunc("GET /api/admin/auth/groups", server.handleListGroups)
	mux.HandleFunc("POST /api/admin/auth/groups", server.handleCreateGroup)
	mux.HandleFunc("PUT /api/admin/auth/groups/{name}", server.handleUpdateGroup)
	mux.HandleFunc("DELETE /api/admin/auth/groups/{name}", server.handleDeleteGroup)
	mux.HandleFunc("GET /api/admin/auth/roles", server.handleListRoles)
	mux.HandleFunc("POST /api/admin/auth/roles", server.handleCreateRole)
	mux.HandleFunc("PUT /api/admin/auth/roles/{name}", server.handleUpdateRole)
	mux.HandleFunc("DELETE /api/admin/auth/roles/{name}", server.handleDeleteRole)
	mux.HandleFunc("GET /api/admin/auth/rolebindings", server.handleListRoleBindings)
	mux.HandleFunc("POST /api/admin/auth/rolebindings", server.handleCreateRoleBinding)
	mux.HandleFunc("PUT /api/admin/auth/rolebindings/{name}", server.handleUpdateRoleBinding)
	mux.HandleFunc("DELETE /api/admin/auth/rolebindings/{name}", server.handleDeleteRoleBinding)
	mux.HandleFunc("GET /api/projects/{project}/repositories", server.handleListProjectRepositories)
	mux.HandleFunc("POST /api/projects/{project}/repositories", server.handleCreateProjectRepository)
	mux.HandleFunc("DELETE /api/projects/{project}/repositories/{repo}", server.handleDeleteProjectRepository)
	mux.HandleFunc("GET /api/tenants/{tenant}/repositories", server.handleListTenantRepositories)
	mux.HandleFunc("POST /api/tenants/{tenant}/repositories", server.handleCreateTenantRepository)
	mux.HandleFunc("DELETE /api/tenants/{tenant}/repositories/{repo}", server.handleDeleteTenantRepository)
	server.handler = server.withRequestID(
		withJSON(
			server.withRequestLogging(
				server.withMetrics(
					server.withCSRF(
						server.withAuthentication(
							server.withAudit(mux),
						),
					),
				),
			),
		),
	)
	return server, nil
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) MetricsHandler() http.Handler {
	if s.metrics == nil {
		return http.NotFoundHandler()
	}
	return s.metrics.handler()
}

func (s *Server) withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requiresCSRF(r) {
			next.ServeHTTP(w, r)
			return
		}
		expected, err := r.Cookie(csrfCookieName)
		token := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
		if err != nil || token == "" || expected.Value == "" || !secureCompare(token, expected.Value) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf token required"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withAuthentication(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" || r.URL.Path == "/metrics" || r.URL.Path == "/api/auth/config" || r.URL.Path == "/api/auth/session" || r.URL.Path == "/api/auth/login" || r.URL.Path == "/api/auth/logout" || r.URL.Path == "/api/auth/callback" {
			next.ServeHTTP(w, r)
			return
		}
		if s.auth == nil {
			next.ServeHTTP(w, r)
			return
		}
		if s.isKubernetesProxyRequest(r) {
			// The proxy handlers authenticate the caller themselves: they match
			// the bearer token against Secrets labelled
			// servicer.io/purpose=namespace-access and enforce the namespace
			// allowlist. Those tokens are minted by the manager for generated
			// kubeconfigs, are not OIDC id_tokens, and must not be pushed through
			// the OIDC-only bearer path, which would answer 401 before the proxy
			// ever runs.
			next.ServeHTTP(w, r)
			return
		}
		result, err := s.auth.Authenticate(r.Context(), r)
		if err != nil {
			if result.ClearSession {
				http.SetCookie(w, clearAuthCookie(r, authSessionCookieName))
			}
			if s.metrics != nil {
				s.metrics.authFailuresTotal.Inc()
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication failed"})
			return
		}
		if result.Session != nil {
			encoded, encodeErr := s.auth.sessionCodec.Encode(result.Session)
			if encodeErr == nil {
				http.SetCookie(w, authCookie(r, authSessionCookieName, encoded, 24*time.Hour))
			}
		}
		next.ServeHTTP(w, withActor(r, result.Actor))
	})
}

// isKubernetesProxyRequest reports whether r is routed to one of the Kubernetes
// API proxy handlers and carries a bearer token. Resolution goes through the
// mux so the decision matches the handler that will actually run: only the
// proxy patterns bypass session/OIDC authentication, while registered API
// routes such as /api/instances still require it.
func (s *Server) isKubernetesProxyRequest(r *http.Request) bool {
	if s.mux == nil || bearerToken(r.Header.Get("Authorization")) == "" {
		return false
	}
	_, pattern := s.mux.Handler(r)
	return isKubernetesProxyPattern(pattern)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	response, err := s.auth.Config(context.Background())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeJSON(w, http.StatusOK, AuthSessionResponse{Mode: "multi", Authenticated: false})
		return
	}
	response, session, _ := s.auth.SessionFromRequest(r.Context(), r)
	if session != nil {
		if encoded, err := s.auth.sessionCodec.Encode(session); err == nil {
			http.SetCookie(w, authCookie(r, authSessionCookieName, encoded, 24*time.Hour))
		}
		// Ensure browsers with an existing auth session always have a CSRF token cookie.
		// This self-heals upgraded sessions that predate CSRF issuance at login.
		s.ensureCSRFCookie(w, r)
	} else {
		http.SetCookie(w, clearAuthCookie(r, authSessionCookieName))
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		providerName := strings.TrimSpace(r.URL.Query().Get("provider"))
		if providerName == "" {
			providerName = s.auth.defaultProviderName(r.Context(), []platformv1alpha1.AuthProviderType{platformv1alpha1.AuthProviderTypeOIDC})
		}
		if err := s.auth.StartLogin(r.Context(), w, r, providerName, absoluteRedirectURL(r, defaultOIDCRedirect)); err != nil {
			writeError(w, r, err)
		}
	case http.MethodPost:
		var req loginRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		rateLimitKey := loginRateLimitKey(r, req.Provider, req.Username)
		if s.loginLimit != nil && !s.loginLimit.Allow(rateLimitKey) {
			slog.Warn(
				"login request throttled",
				"provider", strings.TrimSpace(req.Provider),
				"username", strings.TrimSpace(req.Username),
				"clientIp", verifiedClientIP(r),
			)
			s.recordAudit(r.Context(), AuditEventSummary{
				Time:      time.Now().UTC().Format(time.RFC3339),
				Type:      "Auth",
				RequestID: requestIDFromContext(r.Context()),
				Subject:   strings.TrimSpace(req.Username),
				Action:    "login",
				Actor:     strings.TrimSpace(req.Username),
				Phase:     "Failed",
				Reason:    "RateLimited",
				Message:   "login temporarily locked after repeated failures",
				Involved:  "AuthProvider/" + strings.TrimSpace(req.Provider),
			})
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed login attempts"})
			return
		}
		if err := s.auth.CompletePasswordLogin(r.Context(), w, r, req); err != nil {
			if s.loginLimit != nil {
				s.loginLimit.RecordFailure(rateLimitKey)
			}
			s.recordAudit(r.Context(), AuditEventSummary{
				Time:      time.Now().UTC().Format(time.RFC3339),
				Type:      "Auth",
				RequestID: requestIDFromContext(r.Context()),
				Subject:   strings.TrimSpace(req.Username),
				Action:    "login",
				Actor:     strings.TrimSpace(req.Username),
				Phase:     "Failed",
				Reason:    "InvalidCredentials",
				Message:   err.Error(),
				Involved:  "AuthProvider/" + strings.TrimSpace(req.Provider),
			})
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		if s.loginLimit != nil {
			s.loginLimit.Reset(rateLimitKey)
		}
		s.ensureCSRFCookie(w, r)
		s.recordAudit(r.Context(), AuditEventSummary{
			Time:      time.Now().UTC().Format(time.RFC3339),
			Type:      "Auth",
			RequestID: requestIDFromContext(r.Context()),
			Subject:   strings.TrimSpace(req.Username),
			Action:    "login",
			Actor:     strings.TrimSpace(req.Username),
			Phase:     "Succeeded",
			Involved:  "AuthProvider/" + strings.TrimSpace(req.Provider),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	if err := s.auth.HandleCallback(r.Context(), w, r, absoluteRedirectURL(r, defaultOIDCRedirect)); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, clearAuthCookie(r, authSessionCookieName))
	http.SetCookie(w, clearAuthCookie(r, authFlowCookieName))
	http.SetCookie(w, clearAuthCookie(r, csrfCookieName))
	s.recordAudit(r.Context(), AuditEventSummary{
		Time:      time.Now().UTC().Format(time.RFC3339),
		Type:      "Auth",
		RequestID: requestIDFromContext(r.Context()),
		Action:    "logout",
		Actor:     actorFromRequest(r).UserName,
		Phase:     "Succeeded",
		Involved:  "Session",
	})
	http.Redirect(w, r, s.auth.LogoutRedirectURL(r.Context(), r), http.StatusFound) // #nosec G710 -- Redirect target is constrained by LogoutRedirectURL validation.
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireRole(w, r, rolePlatformAdmin, roleTenantOperator, roleServiceConsumer)
	if !ok {
		return
	}
	ctx := r.Context()
	tenants, projects, instances, actions, err := s.loadCore(ctx)
	if err != nil {
		writeError(w, r, err)
		return
	}

	tenants.Items = visibleTenants(actor, tenants.Items)
	projects.Items = visibleProjects(actor, projects.Items, tenants.Items)
	instances.Items = visibleInstances(actor, instances.Items, projects.Items, tenants.Items)
	actions.Items = visibleActions(actor, actions.Items, instances.Items)

	response := OverviewResponse{
		Tenants:       safeOverviewCount(len(tenants.Items)),
		Projects:      safeOverviewCount(len(projects.Items)),
		Instances:     safeOverviewCount(len(instances.Items)),
		RecentActions: actionSummaries(actions.Items, 6),
	}
	for _, instance := range instances.Items {
		switch instance.Status.Phase {
		case "Ready":
			response.ReadyInstances++
			response.Health.Ready++
		case "Provisioning", "Materialized", "PendingPlacement", "PendingDependencies":
			response.Health.Provisioning++
		case "Failed":
			response.Health.Failed++
		default:
			response.Health.Other++
		}
	}
	for _, action := range actions.Items {
		switch action.Status.Phase {
		case "PendingApproval", "Queued", "Running":
			response.PendingActions++
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func safeOverviewCount(length int) int32 {
	if length > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(length) // #nosec G115 -- Value is bounds-checked above.
}

func (s *Server) handleTenants(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireRole(w, r, rolePlatformAdmin, roleTenantOperator, roleServiceConsumer)
	if !ok {
		return
	}
	ctx := r.Context()
	page, err := pageQueryFromRequest(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	tenants, projects, instances, _, err := s.loadCore(ctx)
	if err != nil {
		writeError(w, r, err)
		return
	}
	tenants.Items = visibleTenants(actor, tenants.Items)
	projects.Items = visibleProjects(actor, projects.Items, tenants.Items)
	instances.Items = visibleInstances(actor, instances.Items, projects.Items, tenants.Items)

	projectCounts := map[string]int32{}
	for _, project := range projects.Items {
		projectCounts[project.Spec.TenantRef.Name]++
	}
	instanceCounts := map[string]int32{}
	projectTenants := map[string]string{}
	for _, project := range projects.Items {
		projectTenants[project.Name] = project.Spec.TenantRef.Name
	}
	for _, instance := range instances.Items {
		instanceCounts[projectTenants[instance.Spec.ProjectRef.Name]]++
	}

	response := make([]TenantSummary, 0, len(tenants.Items))
	for _, tenant := range tenants.Items {
		summary := TenantSummary{
			Name:                  tenant.Name,
			DisplayName:           displayName(tenant.Spec.DisplayName, tenant.Name),
			Phase:                 tenant.Status.Phase,
			AllowedServiceClasses: append([]string(nil), tenant.Spec.AllowedServiceClasses...),
			ProjectCount:          projectCounts[tenant.Name],
			InstanceCount:         instanceCounts[tenant.Name],
			Owners:                append([]string(nil), tenant.Spec.Owners.Users...),
		}
		if page.query != "" {
			searchFields := strings.ToLower(strings.Join([]string{
				summary.Name,
				summary.DisplayName,
				summary.Phase,
				strings.Join(summary.Owners, " "),
			}, " "))
			if !strings.Contains(searchFields, page.query) {
				continue
			}
		}
		response = append(response, summary)
	}
	sort.Slice(response, func(i, j int) bool { return response[i].Name < response[j].Name })
	start, end := paginateRange(len(response), page.offset, page.limit)
	response = response[start:end]
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireRole(w, r, rolePlatformAdmin, roleTenantOperator, roleServiceConsumer)
	if !ok {
		return
	}
	ctx := r.Context()
	page, err := pageQueryFromRequest(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	tenants, projects, instances, _, err := s.loadCore(ctx)
	if err != nil {
		writeError(w, r, err)
		return
	}
	projects.Items = visibleProjects(actor, projects.Items, tenants.Items)
	instances.Items = visibleInstances(actor, instances.Items, projects.Items, tenants.Items)
	instanceCounts := map[string]int32{}
	for _, instance := range instances.Items {
		instanceCounts[instance.Spec.ProjectRef.Name]++
	}

	response := make([]ProjectSummary, 0, len(projects.Items))
	for _, project := range projects.Items {
		summary := ProjectSummary{
			Name:          project.Name,
			DisplayName:   displayName(project.Spec.DisplayName, project.Name),
			TenantName:    project.Spec.TenantRef.Name,
			Environment:   string(project.Spec.Environment),
			Phase:         project.Status.Phase,
			ClusterName:   project.Status.Placement.ClusterName,
			NamespaceMode: string(project.Spec.NamespaceStrategy.Mode),
			InstanceCount: instanceCounts[project.Name],
		}
		if page.query != "" {
			searchFields := strings.ToLower(strings.Join([]string{
				summary.Name,
				summary.DisplayName,
				summary.TenantName,
				summary.Environment,
				summary.Phase,
				summary.ClusterName,
			}, " "))
			if !strings.Contains(searchFields, page.query) {
				continue
			}
		}
		response = append(response, summary)
	}
	sort.Slice(response, func(i, j int) bool { return response[i].Name < response[j].Name })
	start, end := paginateRange(len(response), page.offset, page.limit)
	response = response[start:end]
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireRole(w, r, rolePlatformAdmin, roleTenantOperator, roleServiceConsumer)
	if !ok {
		return
	}
	var classes platformv1alpha1.ServiceClassList
	var plans platformv1alpha1.ServicePlanList
	if err := s.client.List(r.Context(), &classes); err != nil {
		writeError(w, r, err)
		return
	}
	if err := s.client.List(r.Context(), &plans); err != nil {
		writeError(w, r, err)
		return
	}
	allowedByTenant := map[string]struct{}{}
	if !actor.isPlatformAdmin() {
		var tenants platformv1alpha1.TenantList
		if err := s.client.List(r.Context(), &tenants); err != nil {
			writeError(w, r, err)
			return
		}
		for _, tenant := range visibleTenants(actor, tenants.Items) {
			for _, className := range tenant.Spec.AllowedServiceClasses {
				allowedByTenant[className] = struct{}{}
			}
		}
	}
	plansByClass := map[string][]platformv1alpha1.ServicePlan{}
	for _, plan := range plans.Items {
		plansByClass[plan.Spec.ServiceClassRef.Name] = append(plansByClass[plan.Spec.ServiceClassRef.Name], plan)
	}

	response := make([]CatalogEntry, 0, len(classes.Items))
	for _, class := range classes.Items {
		if _, ok := implementedProducts[class.Name]; !ok {
			continue
		}
		if !class.Spec.Published && !class.Status.Published {
			continue
		}
		if !actor.isPlatformAdmin() {
			if _, ok := allowedByTenant[class.Name]; !ok {
				continue
			}
		}
		contract, _ := adapters.KnownContract(adapters.ServiceClass(class.Name))
		entry := CatalogEntry{
			Name:         class.Name,
			DisplayName:  serviceClassDisplayName(class.Name, class.Spec.DisplayName),
			Category:     class.Spec.Category,
			Driver:       class.Spec.Driver,
			Published:    class.Status.Published || class.Spec.Published,
			Description:  productDescription(class.Name),
			Capabilities: serviceClassCapabilities(class),
			Actions:      actionSpecs(contract.Actions),
		}
		for _, plan := range plansByClass[class.Name] {
			entry.Plans = append(entry.Plans, CatalogPlan{
				Name:           plan.Name,
				DisplayName:    displayName(plan.Spec.DisplayName, plan.Name),
				Tier:           plan.Spec.Tier,
				Topology:       plan.Spec.Topology,
				DefaultVersion: plan.Spec.DefaultVersion,
				Published:      plan.Status.Published || entry.Published,
			})
		}
		sort.Slice(entry.Plans, func(i, j int) bool { return entry.Plans[i].Name < entry.Plans[j].Name })
		response = append(response, entry)
	}
	sort.Slice(response, func(i, j int) bool { return response[i].Name < response[j].Name })
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleInstances(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireRole(w, r, rolePlatformAdmin, roleTenantOperator, roleServiceConsumer)
	if !ok {
		return
	}
	ctx := r.Context()
	page, err := pageQueryFromRequest(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	tenants, projects, instances, _, err := s.loadCore(ctx)
	if err != nil {
		writeError(w, r, err)
		return
	}
	projects.Items = visibleProjects(actor, projects.Items, tenants.Items)
	instances.Items = visibleInstances(actor, instances.Items, projects.Items, tenants.Items)
	classes, plans, err := s.classPlanMaps(ctx)
	if err != nil {
		writeError(w, r, err)
		return
	}
	projectTenants := projectTenantMap(projects.Items)

	response := make([]InstanceSummary, 0, len(instances.Items))
	for _, instance := range instances.Items {
		summary := summarizeInstance(instance, projectTenants, classes, plans)
		if page.query != "" {
			searchFields := strings.ToLower(strings.Join([]string{
				summary.Name,
				summary.DisplayName,
				summary.ProjectName,
				summary.TenantName,
				summary.ProductClass,
				summary.PlanName,
				summary.Phase,
				summary.Health,
				summary.ClusterName,
				summary.Namespace,
			}, " "))
			if !strings.Contains(searchFields, page.query) {
				continue
			}
		}
		response = append(response, summary)
	}
	sort.Slice(response, func(i, j int) bool { return response[i].Name < response[j].Name })
	start, end := paginateRange(len(response), page.offset, page.limit)
	response = response[start:end]
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleInstanceDetail(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireRole(w, r, rolePlatformAdmin, roleTenantOperator, roleServiceConsumer)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "instance name is required"})
		return
	}
	ctx := r.Context()
	var instance platformv1alpha1.ServiceInstance
	if err := s.client.Get(ctx, client.ObjectKey{Name: name}, &instance); err != nil {
		writeError(w, r, err)
		return
	}
	if !s.authorizeInstance(ctx, actor, &instance) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "instance is outside your authorized tenancy"})
		return
	}
	var projects platformv1alpha1.ProjectList
	var actions platformv1alpha1.ActionRequestList
	if err := s.client.List(ctx, &projects); err != nil {
		writeError(w, r, err)
		return
	}
	if err := s.client.List(ctx, &actions); err != nil {
		writeError(w, r, err)
		return
	}
	classes, plans, err := s.classPlanMaps(ctx)
	if err != nil {
		writeError(w, r, err)
		return
	}

	summary := summarizeInstance(instance, projectTenantMap(projects.Items), classes, plans)
	detail := InstanceDetail{
		InstanceSummary: summary,
		Runtime:         runtimeSummary(instance),
		Delivery: DeliverySummary{
			SyncPhase:       instance.Status.Sync.Phase,
			ApplicationName: instance.Status.Sync.ApplicationName,
			Message:         instance.Status.Sync.Message,
			ArgoStatus:      argoStatus(instance),
			RuntimeStatus:   runtimeStatus(instance),
		},
		Desired: ProductRequest{
			Name:         instance.Name,
			ProjectName:  instance.Spec.ProjectRef.Name,
			ServiceClass: instance.Spec.ServiceClassRef.Name,
			ServicePlan:  instance.Spec.ServicePlanRef.Name,
			Version:      instance.Spec.Version,
			Parameters:   parametersMap(instance),
		},
		Artifact: ArtifactSummary{
			Revision: instance.Status.Artifact.Revision,
			Path:     instance.Status.Artifact.Path,
			Count:    instance.Status.Artifact.Count,
		},
		Credentials:      credentialSummaries(instance.Name, instance.Status.CredentialRefs),
		Conditions:       conditionSummaries(instance.Status.Conditions),
		Topology:         cacheTopologySummary(instance.Status.CacheTopology),
		Messaging:        messagingSummary(instance),
		AvailableActions: availableActions(instance.Spec.ServiceClassRef.Name),
		RecentActions:    actionsForTarget(actions.Items, instance.Name, 8),
		Events:           s.eventsForTarget(r, instance.Name, 8),
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) loadCore(ctx context.Context) (platformv1alpha1.TenantList, platformv1alpha1.ProjectList, platformv1alpha1.ServiceInstanceList, platformv1alpha1.ActionRequestList, error) {
	var tenants platformv1alpha1.TenantList
	var projects platformv1alpha1.ProjectList
	var instances platformv1alpha1.ServiceInstanceList
	var actions platformv1alpha1.ActionRequestList
	if err := s.client.List(ctx, &tenants); err != nil {
		return tenants, projects, instances, actions, err
	}
	if err := s.client.List(ctx, &projects); err != nil {
		return tenants, projects, instances, actions, err
	}
	if err := s.client.List(ctx, &instances); err != nil {
		return tenants, projects, instances, actions, err
	}
	if err := s.client.List(ctx, &actions); err != nil {
		return tenants, projects, instances, actions, err
	}
	return tenants, projects, instances, actions, nil
}

func (s *Server) classPlanMaps(ctx context.Context) (map[string]platformv1alpha1.ServiceClass, map[string]platformv1alpha1.ServicePlan, error) {
	var classes platformv1alpha1.ServiceClassList
	var plans platformv1alpha1.ServicePlanList
	if err := s.client.List(ctx, &classes); err != nil {
		return nil, nil, err
	}
	if err := s.client.List(ctx, &plans); err != nil {
		return nil, nil, err
	}
	classMap := map[string]platformv1alpha1.ServiceClass{}
	for _, class := range classes.Items {
		classMap[class.Name] = class
	}
	planMap := map[string]platformv1alpha1.ServicePlan{}
	for _, plan := range plans.Items {
		planMap[plan.Name] = plan
	}
	return classMap, planMap, nil
}

func withJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, args ...any) {
	var (
		r   *http.Request
		err error
	)
	switch len(args) {
	case 1:
		err, _ = args[0].(error)
	case 2:
		r, _ = args[0].(*http.Request)
		err, _ = args[1].(error) // #nosec G602 -- Guarded by the len(args) == 2 case.
	}
	if err == nil {
		err = errors.New("internal server error")
	}
	status := http.StatusInternalServerError
	code := "internal_error"
	message := "internal server error"
	switch {
	case errors.Is(err, context.Canceled):
		status = http.StatusRequestTimeout
		code = "request_canceled"
		message = "request canceled"
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
		code = "request_timeout"
		message = "request timed out"
	case meta.IsNoMatchError(err):
		status = http.StatusServiceUnavailable
		code = "dependency_unavailable"
		message = "service temporarily unavailable"
	}
	logger := slog.With(
		"status", status,
		"code", code,
		"path", requestPath(r),
		"method", requestMethod(r),
		"requestId", strings.TrimSpace(requestHeader(r, requestIDHeader)),
	)
	logger.Error("request failed", "error", err.Error())
	response := map[string]string{
		"error": message,
		"code":  code,
	}
	if r != nil {
		if requestID := strings.TrimSpace(requestHeader(r, requestIDHeader)); requestID != "" {
			response["requestId"] = requestID
		}
	}
	writeJSON(w, status, response)
}

func requestPath(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	return r.URL.Path
}

func requestMethod(r *http.Request) string {
	if r == nil {
		return ""
	}
	return r.Method
}

func requestHeader(r *http.Request, name string) string {
	if r == nil {
		return ""
	}
	return r.Header.Get(name)
}

func displayName(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func serviceClassDisplayName(className, value string) string {
	trimmed := strings.TrimSpace(value)
	if contract, ok := adapters.KnownContract(adapters.ServiceClass(className)); ok {
		if className == string(adapters.ServiceClassArgoApp) {
			if trimmed == "" || strings.EqualFold(trimmed, "Argo CD Application") || strings.EqualFold(trimmed, "ArgoCD Application") {
				return contract.FriendlyName
			}
		}
		if trimmed == "" {
			return contract.FriendlyName
		}
	}
	return displayName(trimmed, className)
}
