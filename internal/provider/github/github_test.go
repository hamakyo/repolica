package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hamakyo/repolica/internal/config"
	"github.com/hamakyo/repolica/internal/provider"
)

func TestDiscoverUserRepositoriesAcrossPages(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization header = %q, want Bearer test-token", got)
		}
		if strings.Contains(r.URL.String(), "test-token") {
			t.Errorf("request URL contains token: %q", r.URL.String())
		}
		if r.URL.Path != "/user/repos" {
			t.Errorf("request path = %q, want /user/repos", r.URL.Path)
		}
		if got := r.URL.Query().Get("affiliation"); got != "owner" {
			t.Errorf("affiliation = %q, want owner", got)
		}
		if got := r.URL.Query().Get("visibility"); got != "all" {
			t.Errorf("visibility = %q, want all", got)
		}
		if got := r.URL.Query().Get("per_page"); got != "100" {
			t.Errorf("per_page = %q, want 100", got)
		}

		switch r.URL.Query().Get("page") {
		case "1":
			w.Header().Set("Link", fmt.Sprintf("<%s/user/repos?page=2&per_page=100&affiliation=owner&visibility=all>; rel=\"next\"", server.URL))
			writeJSON(t, w, []apiRepository{{
				ID:         101,
				Name:       "public-repo",
				FullName:   "octocat/public-repo",
				Visibility: "public",
				Owner:      apiOwner{Login: "octocat"},
				CloneURL:   "https://github.com/octocat/public-repo.git",
				HTMLURL:    "https://github.com/octocat/public-repo",
			}})
		case "2":
			writeJSON(t, w, []apiRepository{{
				ID:         102,
				Name:       "private-repo",
				FullName:   "octocat/private-repo",
				Private:    true,
				Visibility: "private",
				Owner:      apiOwner{Login: "octocat"},
				CloneURL:   "https://github.com/octocat/private-repo.git",
			}})
		default:
			http.Error(w, "unexpected page", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL+"/", "test-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
	}, config.RepositoryFilter{}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	repositories, err := source.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(repositories) != 2 {
		t.Fatalf("Discover() returned %d repositories, want 2", len(repositories))
	}
	if repositories[0].ID != "101" || repositories[0].Visibility != provider.VisibilityPublic {
		t.Errorf("first repository = %#v", repositories[0])
	}
	if repositories[1].ID != "102" || repositories[1].Visibility != provider.VisibilityPrivate {
		t.Errorf("second repository = %#v", repositories[1])
	}
}

func TestDiscoverOrganizationRepositories(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/orgs/acme/repos" {
			t.Errorf("request path = %q, want /orgs/acme/repos", r.URL.Path)
		}
		if got := r.URL.Query().Get("type"); got != "all" {
			t.Errorf("type = %q, want all", got)
		}
		if r.URL.Query().Get("affiliation") != "" || r.URL.Query().Get("visibility") != "" {
			t.Errorf("organization request has user-only query parameters: %v", r.URL.Query())
		}
		writeJSON(t, w, []apiRepository{{
			ID:       201,
			Name:     "service",
			FullName: "acme/service",
			Owner:    apiOwner{Login: "acme"},
			CloneURL: "https://github.com/acme/service.git",
		}})
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL, "org-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider:     config.ProviderGitHub,
		Organization: "acme",
	}, config.RepositoryFilter{}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	repositories, err := source.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(repositories) != 1 || repositories[0].FullName != "acme/service" {
		t.Fatalf("Discover() = %#v, want acme/service", repositories)
	}
}

func TestDiscoverAppliesVisibilityIncludeAndExcludeFilters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []apiRepository{
			{
				ID:         301,
				Name:       "keep",
				FullName:   "octocat/keep",
				Visibility: "public",
				Owner:      apiOwner{Login: "octocat"},
				CloneURL:   "https://github.com/octocat/keep.git",
			},
			{
				ID:         302,
				Name:       "excluded",
				FullName:   "octocat/excluded",
				Visibility: "public",
				Owner:      apiOwner{Login: "octocat"},
				CloneURL:   "https://github.com/octocat/excluded.git",
			},
			{
				ID:         303,
				Name:       "private-keep",
				FullName:   "octocat/private-keep",
				Private:    true,
				Visibility: "private",
				Owner:      apiOwner{Login: "octocat"},
				CloneURL:   "https://github.com/octocat/private-keep.git",
			},
		})
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL, "filter-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
	}, config.RepositoryFilter{
		Visibility: []config.Visibility{config.VisibilityPublic},
		Include:    []string{"octocat/keep", "octocat/excluded"},
		Exclude:    []string{"octocat/excluded"},
	}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	repositories, err := source.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(repositories) != 1 || repositories[0].FullName != "octocat/keep" {
		t.Fatalf("Discover() = %#v, want only octocat/keep", repositories)
	}
}

func TestDiscoverEmptyUser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []apiRepository{})
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL, "empty-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
	}, config.RepositoryFilter{}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	repositories, err := source.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(repositories) != 0 {
		t.Fatalf("Discover() returned %d repositories, want 0", len(repositories))
	}
}

func TestDiscoverAllowsSuccessfulPagesLargerThanErrorBodyLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			writeJSON(t, w, []apiRepository{})
			return
		}

		repositories := make([]map[string]any, pageSize)
		for index := range repositories {
			repositories[index] = map[string]any{
				"id":          3500 + index,
				"name":        fmt.Sprintf("repo-%d", index),
				"full_name":   fmt.Sprintf("octocat/repo-%d", index),
				"owner":       map[string]string{"login": "octocat"},
				"clone_url":   fmt.Sprintf("https://github.com/octocat/repo-%d.git", index),
				"description": strings.Repeat("large-success-response-", 40),
			}
		}
		writeJSON(t, w, repositories)
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL, "large-response-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
	}, config.RepositoryFilter{}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	repositories, err := source.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	if len(repositories) != pageSize {
		t.Fatalf("Discover() returned %d repositories, want %d", len(repositories), pageSize)
	}
}

func TestDiscoverClassifiesAuthenticationFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		writeJSON(t, w, map[string]string{"message": "Bad credentials"})
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL, "super-secret-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
	}, config.RepositoryFilter{}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	_, err = source.Discover(context.Background())
	var authenticationError *AuthenticationError
	if !errors.As(err, &authenticationError) {
		t.Fatalf("Discover() error = %T %v, want AuthenticationError", err, err)
	}
	if authenticationError.StatusCode != http.StatusUnauthorized {
		t.Errorf("authentication status = %d, want 401", authenticationError.StatusCode)
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatalf("authentication error leaked token: %v", err)
	}
}

func TestDiscoverKeepsAPIErrorsDistinctFromAuthenticationErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(t, w, map[string]string{"message": "temporary outage"})
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL, "api-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
	}, config.RepositoryFilter{}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	_, err = source.Discover(context.Background())
	var apiError *APIError
	if !errors.As(err, &apiError) {
		t.Fatalf("Discover() error = %T %v, want APIError", err, err)
	}
	var authenticationError *AuthenticationError
	if errors.As(err, &authenticationError) {
		t.Fatalf("Discover() error = %v, should not be AuthenticationError", err)
	}
	if apiError.StatusCode != http.StatusInternalServerError {
		t.Errorf("API status = %d, want 500", apiError.StatusCode)
	}
}

func TestDiscoverClassifiesRepositoryMappingFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []apiRepository{{
			ID:       401,
			Name:     "broken",
			FullName: "octocat/broken",
			Owner:    apiOwner{Login: "octocat"},
		}})
	}))
	defer server.Close()

	client, err := NewClientWithBaseURL(server.URL, "mapping-token", server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBaseURL() error = %v", err)
	}
	source, err := NewSourceWithClient(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
	}, config.RepositoryFilter{}, client)
	if err != nil {
		t.Fatalf("NewSourceWithClient() error = %v", err)
	}

	_, err = source.Discover(context.Background())
	var repositoryError *RepositoryError
	if !errors.As(err, &repositoryError) {
		t.Fatalf("Discover() error = %T %v, want RepositoryError", err, err)
	}
	if !strings.Contains(err.Error(), "octocat/broken") {
		t.Errorf("RepositoryError = %v, want repository identity", err)
	}
	if strings.Contains(err.Error(), "mapping-token") {
		t.Fatalf("repository error leaked token: %v", err)
	}
}

func TestNewSourceResolvesTokenOnlyAtConstruction(t *testing.T) {
	t.Setenv("REPOLICA_GITHUB_TEST_TOKEN", "resolved-token")
	source, err := NewSource(config.SourceConfig{
		Provider: config.ProviderGitHub,
		Owner:    "octocat",
		TokenEnv: "REPOLICA_GITHUB_TEST_TOKEN",
	}, config.RepositoryFilter{}, nil)
	if err != nil {
		t.Fatalf("NewSource() error = %v", err)
	}
	if source.client.token != "resolved-token" {
		t.Fatal("NewSource() did not resolve configured token")
	}
}

func TestMapRepositoryPrefersHTTPSCloneURL(t *testing.T) {
	repository, err := mapRepository(apiRepository{
		ID:       501,
		Name:     "repo",
		FullName: "octocat/repo",
		Owner:    apiOwner{Login: "octocat"},
		CloneURL: "https://github.com/octocat/repo.git",
		GitURL:   "git://github.com/octocat/repo.git",
		SSHURL:   "git@github.com:octocat/repo.git",
	})
	if err != nil {
		t.Fatalf("mapRepository() error = %v", err)
	}
	if repository.FetchURL != "https://github.com/octocat/repo.git" {
		t.Errorf("FetchURL = %q, want HTTPS clone URL", repository.FetchURL)
	}
}

func writeJSON(t *testing.T, writer http.ResponseWriter, value any) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		t.Errorf("json.Encode() error = %v", err)
	}
}
