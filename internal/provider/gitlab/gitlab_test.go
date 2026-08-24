package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hamakyo/repolica/internal/config"
	"github.com/hamakyo/repolica/internal/provider"
)

func TestEnsureRepositoryReusesExactExistingProject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertGitLabRequest(t, r, "gitlab-token")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/hamakyo":
			writeJSON(t, w, apiNamespace{ID: 7, Path: "hamakyo", FullPath: "hamakyo"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/projects/"):
			if r.URL.Path != "/api/v4/projects/hamakyo/service" {
				t.Errorf("project lookup path = %q, want encoded full path", r.URL.Path)
			}
			writeJSON(t, w, apiProject{
				ID:                91,
				Name:              "service",
				Path:              "service",
				PathWithNamespace: "hamakyo/service",
				Visibility:        "private",
				HTTPURLToRepo:     "https://gitlab.example.com/hamakyo/service.git",
				WebURL:            "https://gitlab.example.com/hamakyo/service",
				Namespace:         apiNamespace{ID: 7, FullPath: "hamakyo"},
			})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	result, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	if err != nil {
		t.Fatalf("EnsureRepository() error = %v", err)
	}
	if result.ID != "91" || result.FullName != "hamakyo/service" || result.PushURL != "https://gitlab.example.com/hamakyo/service.git" {
		t.Fatalf("EnsureRepository() = %#v, want existing project descriptor", result)
	}
	if result.Visibility != provider.VisibilityPrivate {
		t.Errorf("visibility = %q, want private", result.Visibility)
	}
}

func TestEnsureRepositoryCreatesMissingProjectWithNamespaceAndVisibility(t *testing.T) {
	var createPayload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertGitLabRequest(t, r, "gitlab-token")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/group":
			writeJSON(t, w, apiNamespace{ID: 12, Path: "group", FullPath: "group"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/projects/"):
			w.WriteHeader(http.StatusNotFound)
			writeJSON(t, w, map[string]string{"message": "404 Project Not Found"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/projects":
			if err := json.NewDecoder(r.Body).Decode(&createPayload); err != nil {
				t.Errorf("decode create payload error = %v", err)
			}
			writeJSON(t, w, apiProject{
				ID:                92,
				Name:              "service",
				Path:              "service",
				PathWithNamespace: "group/service",
				Visibility:        "public",
				HTTPURLToRepo:     "https://gitlab.example.com/group/service.git",
				WebURL:            "https://gitlab.example.com/group/service",
				Namespace:         apiNamespace{ID: 12, FullPath: "group"},
			})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "group")
	result, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPublic))
	if err != nil {
		t.Fatalf("EnsureRepository() error = %v", err)
	}
	if result.ID != "92" || result.Visibility != provider.VisibilityPublic {
		t.Fatalf("EnsureRepository() = %#v, want created public project", result)
	}
	if got := createPayload["name"]; got != "service" {
		t.Errorf("create name = %#v, want service", got)
	}
	if got := createPayload["path"]; got != "service" {
		t.Errorf("create path = %#v, want service", got)
	}
	if got := createPayload["namespace_id"]; got != float64(12) {
		t.Errorf("create namespace_id = %#v, want 12", got)
	}
	if got := createPayload["visibility"]; got != "public" {
		t.Errorf("create visibility = %#v, want public", got)
	}
}

func TestLookupRepositoryReportsMissingWithoutCreatingProject(t *testing.T) {
	createCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertGitLabRequest(t, r, "gitlab-token")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/hamakyo":
			writeJSON(t, w, apiNamespace{ID: 7, Path: "hamakyo", FullPath: "hamakyo"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/projects/hamakyo/service":
			w.WriteHeader(http.StatusNotFound)
			writeJSON(t, w, map[string]string{"message": "404 Project Not Found"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/projects":
			createCalls++
			http.Error(w, "lookup must not create projects", http.StatusInternalServerError)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.LookupRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	var notFound *ProjectNotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("LookupRepository() error = %T %v, want ProjectNotFoundError", err, err)
	}
	if createCalls != 0 {
		t.Fatalf("LookupRepository() made %d project creation requests, want none", createCalls)
	}
}

func TestEnsureRepositoryRejectsExistingIdentityMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/hamakyo":
			writeJSON(t, w, apiNamespace{ID: 7, Path: "hamakyo", FullPath: "hamakyo"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/projects/"):
			writeJSON(t, w, apiProject{
				ID:                93,
				Name:              "service",
				Path:              "service",
				PathWithNamespace: "other/service",
				Visibility:        "private",
				HTTPURLToRepo:     "https://gitlab.example.com/other/service.git",
				Namespace:         apiNamespace{ID: 99, FullPath: "other"},
			})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	var identityError *ProjectIdentityError
	if !errors.As(err, &identityError) {
		t.Fatalf("EnsureRepository() error = %T %v, want ProjectIdentityError", err, err)
	}
	if !strings.Contains(err.Error(), "path_with_namespace") {
		t.Errorf("identity error = %v, want path mismatch", err)
	}
}

func TestEnsureRepositoryRejectsExistingVisibilityMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/hamakyo":
			writeJSON(t, w, apiNamespace{ID: 7, Path: "hamakyo", FullPath: "hamakyo"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/projects/"):
			writeJSON(t, w, apiProject{
				ID:                94,
				Name:              "service",
				Path:              "service",
				PathWithNamespace: "hamakyo/service",
				Visibility:        "public",
				HTTPURLToRepo:     "https://gitlab.example.com/hamakyo/service.git",
				Namespace:         apiNamespace{ID: 7, FullPath: "hamakyo"},
			})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	var identityError *ProjectIdentityError
	if !errors.As(err, &identityError) {
		t.Fatalf("EnsureRepository() error = %T %v, want ProjectIdentityError", err, err)
	}
	if !strings.Contains(err.Error(), "visibility") {
		t.Errorf("identity error = %v, want visibility mismatch", err)
	}
}

func TestEnsureRepositoryReturnsConflictWithoutOverwriting(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/hamakyo":
			writeJSON(t, w, apiNamespace{ID: 7, Path: "hamakyo", FullPath: "hamakyo"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/projects/"):
			w.WriteHeader(http.StatusNotFound)
			writeJSON(t, w, map[string]string{"message": "404 Project Not Found"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/projects":
			w.WriteHeader(http.StatusConflict)
			writeJSON(t, w, map[string]string{"message": "has already been taken"})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPublic))
	var conflictError *ProjectConflictError
	if !errors.As(err, &conflictError) {
		t.Fatalf("EnsureRepository() error = %T %v, want ProjectConflictError", err, err)
	}
	if !strings.Contains(err.Error(), "hamakyo/service") {
		t.Errorf("conflict error = %v, want project identity", err)
	}
}

func TestEnsureRepositoryResolvesNestedNamespace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertGitLabRequest(t, r, "gitlab-token")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/group/subgroup":
			if got, want := r.URL.EscapedPath(), "/api/v4/namespaces/group%2Fsubgroup"; got != want {
				t.Errorf("namespace lookup path = %q, want %q", got, want)
			}
			writeJSON(t, w, apiNamespace{ID: 17, Path: "subgroup", FullPath: "group/subgroup", ParentID: 11})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/projects/group/subgroup/service":
			writeJSON(t, w, apiProject{
				ID:                95,
				Name:              "service",
				Path:              "service",
				PathWithNamespace: "group/subgroup/service",
				Visibility:        "private",
				HTTPURLToRepo:     "https://gitlab.example.com/group/subgroup/service.git",
				WebURL:            "https://gitlab.example.com/group/subgroup/service",
				Namespace:         apiNamespace{ID: 17, FullPath: "group/subgroup"},
			})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "group/subgroup")
	result, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	if err != nil {
		t.Fatalf("EnsureRepository() error = %v", err)
	}
	if result.ID != "95" || result.FullName != "group/subgroup/service" || result.Namespace != "group/subgroup" {
		t.Fatalf("EnsureRepository() = %#v, want nested namespace project descriptor", result)
	}
}

func TestEnsureRepositoryClassifiesNameTakenBadRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/namespaces/hamakyo":
			writeJSON(t, w, apiNamespace{ID: 7, Path: "hamakyo", FullPath: "hamakyo"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v4/projects/"):
			w.WriteHeader(http.StatusNotFound)
			writeJSON(t, w, map[string]string{"message": "404 Project Not Found"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v4/projects":
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(t, w, map[string]any{
				"message": map[string][]string{
					"name": {"has already been taken"},
					"path": {"has already been taken"},
				},
			})
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPublic))
	var conflictError *ProjectConflictError
	if !errors.As(err, &conflictError) {
		t.Fatalf("EnsureRepository() error = %T %v, want ProjectConflictError", err, err)
	}
}

func TestEnsureRepositoryClassifiesUnauthorizedTarget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(t, w, map[string]string{"message": "401 Unauthorized"})
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	var authenticationError *AuthenticationError
	if !errors.As(err, &authenticationError) {
		t.Fatalf("EnsureRepository() error = %T %v, want AuthenticationError", err, err)
	}
	if strings.Contains(err.Error(), "gitlab-token") {
		t.Fatalf("authentication error leaked token: %v", err)
	}
}

func TestEnsureRepositoryClassifiesPermissionFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		writeJSON(t, w, map[string]string{"message": "403 Forbidden"})
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	var permissionError *PermissionError
	if !errors.As(err, &permissionError) {
		t.Fatalf("EnsureRepository() error = %T %v, want PermissionError", err, err)
	}
}

func TestEnsureRepositoryRejectsMissingNamespace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v4/namespaces/hamakyo" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		writeJSON(t, w, map[string]string{"message": "404 Namespace Not Found"})
	}))
	defer server.Close()

	target := newTestTarget(t, server, "hamakyo")
	_, err := target.EnsureRepository(context.Background(), sourceRepository("service", provider.VisibilityPrivate))
	var namespaceError *NamespaceError
	if !errors.As(err, &namespaceError) {
		t.Fatalf("EnsureRepository() error = %T %v, want NamespaceError", err, err)
	}
}

func TestNewTargetResolvesTokenFromEnvironment(t *testing.T) {
	t.Setenv("REPOLICA_GITLAB_TEST_TOKEN", "resolved-token")
	target, err := NewTarget(config.TargetConfig{
		Provider:  config.ProviderGitLab,
		URL:       "https://gitlab.example.com",
		Namespace: "hamakyo",
		TokenEnv:  "REPOLICA_GITLAB_TEST_TOKEN",
	}, nil)
	if err != nil {
		t.Fatalf("NewTarget() error = %v", err)
	}
	if target.client.token != "resolved-token" {
		t.Fatal("NewTarget() did not resolve configured token")
	}
}

func TestNewTargetRejectsUnsafeNamespace(t *testing.T) {
	_, err := NewTargetWithClient(config.TargetConfig{
		Provider:  config.ProviderGitLab,
		URL:       "https://gitlab.example.com",
		Namespace: "hamakyo/../other",
	}, &Client{})
	if err == nil || !strings.Contains(err.Error(), "unsafe path segment") {
		t.Fatalf("NewTargetWithClient() error = %v, want unsafe namespace error", err)
	}
}

func TestProjectEndpointEscapesNamespaceSeparator(t *testing.T) {
	client, err := NewClientWithBaseURL("https://gitlab.example.com", "token", nil)
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	if got, want := client.projectEndpoint("group/service").EscapedPath(), "/api/v4/projects/group%2Fservice"; got != want {
		t.Errorf("project endpoint = %q, want %q", got, want)
	}
	if got, want := client.namespaceEndpoint("group/subgroup").EscapedPath(), "/api/v4/namespaces/group%2Fsubgroup"; got != want {
		t.Errorf("namespace endpoint = %q, want %q", got, want)
	}
}

func sourceRepository(name string, visibility provider.Visibility) provider.Repository {
	return provider.Repository{
		ID:         "source-" + name,
		Name:       name,
		FullName:   "octocat/" + name,
		Owner:      "octocat",
		Visibility: visibility,
		FetchURL:   "https://github.com/octocat/" + name + ".git",
	}
}

func newTestTarget(t *testing.T, server *httptest.Server, namespace string) *Target {
	t.Helper()
	client, err := NewClientWithBaseURL(server.URL, "gitlab-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	target, err := NewTargetWithClient(config.TargetConfig{
		Provider:  config.ProviderGitLab,
		URL:       server.URL,
		Namespace: namespace,
	}, client)
	if err != nil {
		t.Fatalf("NewTargetWithClient() error = %v", err)
	}
	return target
}

func assertGitLabRequest(t *testing.T, request *http.Request, token string) {
	t.Helper()
	if got := request.Header.Get("PRIVATE-TOKEN"); got != token {
		t.Errorf("PRIVATE-TOKEN header = %q, want %q", got, token)
	}
	if strings.Contains(request.URL.String(), token) {
		t.Errorf("request URL contains token: %q", request.URL.String())
	}
}

func writeJSON(t *testing.T, writer http.ResponseWriter, value any) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		t.Errorf("json.Encode() error = %v", err)
	}
}
