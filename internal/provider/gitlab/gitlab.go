// Package gitlab implements GitLab Self-Managed target project provisioning.
// GitLab API response types stay in this package; callers receive only the
// provider-neutral provider.TargetRepository descriptor.
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hamakyo/repolica/internal/config"
	"github.com/hamakyo/repolica/internal/provider"
)

const (
	apiPath          = "/api/v4/"
	maxErrorBodySize = 64 * 1024
	userAgent        = "repolica/0.1"
)

// AuthenticationError indicates that GitLab credentials were missing or
// rejected.
type AuthenticationError struct {
	Operation  string
	StatusCode int
	Message    string
}

func (e *AuthenticationError) Error() string {
	message := e.Message
	if message == "" {
		message = "credentials were rejected"
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("gitlab authentication failed during %s (HTTP %d): %s", e.Operation, e.StatusCode, message)
	}
	return fmt.Sprintf("gitlab authentication failed during %s: %s", e.Operation, message)
}

// PermissionError indicates that the token was accepted but lacked access to
// the requested namespace or project operation.
type PermissionError struct {
	Operation  string
	StatusCode int
	Message    string
}

func (e *PermissionError) Error() string {
	message := e.Message
	if message == "" {
		message = "permission was denied"
	}
	return fmt.Sprintf("gitlab permission denied during %s (HTTP %d): %s", e.Operation, e.StatusCode, message)
}

// APIError indicates a non-authentication, non-permission GitLab API failure.
type APIError struct {
	Operation  string
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	message := e.Message
	if message == "" {
		message = http.StatusText(e.StatusCode)
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("gitlab API request failed during %s (HTTP %d): %s", e.Operation, e.StatusCode, message)
	}
	return fmt.Sprintf("gitlab API request failed during %s: %s", e.Operation, message)
}

// NamespaceError indicates that the configured namespace could not be
// resolved to one exact GitLab namespace.
type NamespaceError struct {
	Namespace string
	Message   string
}

func (e *NamespaceError) Error() string {
	return fmt.Sprintf("gitlab namespace %q is invalid: %s", e.Namespace, e.Message)
}

// ProjectConflictError indicates that project creation collided with an
// existing or concurrently-created project. Repolica never overwrites it.
type ProjectConflictError struct {
	Project string
	Message string
}

func (e *ProjectConflictError) Error() string {
	return fmt.Sprintf("gitlab project %q could not be provisioned safely: %s", e.Project, e.Message)
}

// ProjectNotFoundError indicates that an exact target project does not exist.
// It is distinct from other API failures so callers can report a missing
// target without falling back to project creation.
type ProjectNotFoundError struct {
	Project string
}

func (e *ProjectNotFoundError) Error() string {
	return fmt.Sprintf("gitlab project %q was not found", e.Project)
}

// ProjectIdentityError indicates that an existing or newly-created project
// does not match the requested namespace, path, or visibility.
type ProjectIdentityError struct {
	Project string
	Message string
}

func (e *ProjectIdentityError) Error() string {
	return fmt.Sprintf("gitlab project %q has an unexpected identity: %s", e.Project, e.Message)
}

// RepositoryIdentityError indicates that the source descriptor cannot be
// mapped to a safe GitLab project name.
type RepositoryIdentityError struct {
	Repository string
	Message    string
}

func (e *RepositoryIdentityError) Error() string {
	return fmt.Sprintf("source repository %q cannot be provisioned on GitLab: %s", e.Repository, e.Message)
}

// Client is an authenticated GitLab REST client. The token is kept in memory
// and sent only through the PRIVATE-TOKEN header.
type Client struct {
	apiBaseURL *url.URL
	httpClient *http.Client
	token      string
}

// NewClient creates a GitLab API client for a configured base URL.
func NewClient(rawBaseURL, token string, httpClient *http.Client) (*Client, error) {
	return NewClientWithBaseURL(rawBaseURL, token, httpClient)
}

// NewClientWithBaseURL creates a client for a GitLab base URL. The /api/v4
// path is appended unless the caller already supplied it.
func NewClientWithBaseURL(rawBaseURL, token string, httpClient *http.Client) (*Client, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, &AuthenticationError{
			Operation: "client configuration",
			Message:   "GitLab token is empty",
		}
	}

	baseURL, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return nil, fmt.Errorf("invalid GitLab base URL: %w", err)
	}
	if baseURL.Scheme != "http" && baseURL.Scheme != "https" {
		return nil, fmt.Errorf("GitLab base URL must use http or https")
	}
	if baseURL.Host == "" {
		return nil, fmt.Errorf("GitLab base URL must include a host")
	}
	if baseURL.User != nil {
		return nil, fmt.Errorf("GitLab base URL must not contain username or password information")
	}
	if baseURL.RawQuery != "" || baseURL.Fragment != "" {
		return nil, fmt.Errorf("GitLab base URL must not contain a query or fragment")
	}

	path := strings.TrimRight(baseURL.Path, "/")
	if !strings.HasSuffix(path, "/api/v4") {
		path += apiPath[:len(apiPath)-1]
	}
	baseURL.Path = path + "/"
	baseURL.RawPath = ""
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	return &Client{
		apiBaseURL: baseURL,
		httpClient: httpClient,
		token:      token,
	}, nil
}

// Target provisions projects in one configured GitLab namespace.
type Target struct {
	client    *Client
	namespace string
}

// NewTarget resolves target.TokenEnv and creates an authenticated GitLab
// target.
func NewTarget(target config.TargetConfig, httpClient *http.Client) (*Target, error) {
	if err := validateTargetConfig(target); err != nil {
		return nil, err
	}
	token, err := target.Token()
	if err != nil {
		return nil, &AuthenticationError{
			Operation: "target configuration",
			Message:   err.Error(),
		}
	}
	client, err := NewClientWithBaseURL(target.URL, token, httpClient)
	if err != nil {
		return nil, err
	}
	return NewTargetWithClient(target, client)
}

// NewTargetWithClient creates a target with an injected client for tests and
// future connection customization.
func NewTargetWithClient(target config.TargetConfig, client *Client) (*Target, error) {
	if err := validateTargetConfig(target); err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("gitlab target requires a non-nil client")
	}
	return &Target{
		client:    client,
		namespace: strings.TrimSpace(target.Namespace),
	}, nil
}

// LookupRepository resolves the configured namespace and reads one exact
// existing project. It never creates or mutates a target project.
func (t *Target) LookupRepository(ctx context.Context, source provider.Repository) (provider.TargetRepository, error) {
	namespace, fullPath, visibility, err := t.resolveRepository(ctx, source)
	if err != nil {
		return provider.TargetRepository{}, err
	}

	project, err := t.lookupProject(ctx, fullPath)
	if err != nil {
		return provider.TargetRepository{}, err
	}
	if err := validateProjectIdentity(project, namespace, fullPath, source.Name, visibility); err != nil {
		return provider.TargetRepository{}, err
	}
	return mapTargetProject(project, namespace, fullPath, visibility)
}

// EnsureRepository resolves the configured namespace, reuses an exact
// existing project, or creates a missing project. It never deletes or mutates
// an existing project automatically.
func (t *Target) EnsureRepository(ctx context.Context, source provider.Repository) (provider.TargetRepository, error) {
	namespace, fullPath, visibility, err := t.resolveRepository(ctx, source)
	if err != nil {
		return provider.TargetRepository{}, err
	}

	project, err := t.lookupProject(ctx, fullPath)
	if err == nil {
		if err := validateProjectIdentity(project, namespace, fullPath, source.Name, visibility); err != nil {
			return provider.TargetRepository{}, err
		}
		return mapTargetProject(project, namespace, fullPath, visibility)
	}

	var notFound *ProjectNotFoundError
	if !errors.As(err, &notFound) {
		return provider.TargetRepository{}, err
	}

	project, err = t.client.createProject(ctx, source.Name, namespace.ID, visibility)
	if err != nil {
		var apiError *APIError
		if errors.As(err, &apiError) && isProjectConflict(apiError) {
			return provider.TargetRepository{}, &ProjectConflictError{
				Project: fullPath,
				Message: apiError.Message,
			}
		}
		return provider.TargetRepository{}, err
	}
	if err := validateProjectIdentity(project, namespace, fullPath, source.Name, visibility); err != nil {
		return provider.TargetRepository{}, err
	}
	return mapTargetProject(project, namespace, fullPath, visibility)
}

func (t *Target) resolveRepository(ctx context.Context, source provider.Repository) (apiNamespace, string, string, error) {
	visibility, err := targetVisibility(source.Visibility)
	if err != nil {
		return apiNamespace{}, "", "", &RepositoryIdentityError{
			Repository: source.FullName,
			Message:    err.Error(),
		}
	}
	if err := validateRepositoryName(source.Name); err != nil {
		return apiNamespace{}, "", "", &RepositoryIdentityError{
			Repository: source.FullName,
			Message:    err.Error(),
		}
	}

	namespace, err := t.client.findNamespace(ctx, t.namespace)
	if err != nil {
		return apiNamespace{}, "", "", err
	}
	namespacePath := namespaceFullPath(namespace)
	fullPath := namespacePath + "/" + source.Name
	return namespace, fullPath, visibility, nil
}

func (t *Target) lookupProject(ctx context.Context, fullPath string) (apiProject, error) {
	project, err := t.client.findProject(ctx, fullPath)
	if err != nil {
		var apiError *APIError
		if errors.As(err, &apiError) && apiError.StatusCode == http.StatusNotFound {
			return apiProject{}, &ProjectNotFoundError{Project: fullPath}
		}
		return apiProject{}, err
	}
	return project, nil
}

func validateTargetConfig(target config.TargetConfig) error {
	if strings.ToLower(strings.TrimSpace(target.Provider)) != config.ProviderGitLab {
		return fmt.Errorf("gitlab target requires provider %q", config.ProviderGitLab)
	}
	if strings.TrimSpace(target.URL) == "" {
		return fmt.Errorf("gitlab target URL is required")
	}
	if err := validateNamespace(strings.TrimSpace(target.Namespace)); err != nil {
		return err
	}
	return nil
}

func validateNamespace(namespace string) error {
	if namespace == "" {
		return fmt.Errorf("gitlab target namespace is required")
	}
	if strings.ContainsAny(namespace, "\t\r\n ") || strings.HasPrefix(namespace, "/") || strings.HasSuffix(namespace, "/") || strings.Contains(namespace, "//") {
		return fmt.Errorf("gitlab target namespace %q must be a slash-separated path without whitespace or empty segments", namespace)
	}
	for _, part := range strings.Split(namespace, "/") {
		if part == "." || part == ".." {
			return fmt.Errorf("gitlab target namespace %q contains an unsafe path segment", namespace)
		}
	}
	return nil
}

func validateRepositoryName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("repository name is empty")
	}
	if strings.ContainsAny(name, "/\\\t\r\n ") || name == "." || name == ".." {
		return fmt.Errorf("repository name %q is not a safe GitLab project path", name)
	}
	return nil
}

func targetVisibility(visibility provider.Visibility) (string, error) {
	switch visibility {
	case provider.VisibilityPublic:
		return "public", nil
	case provider.VisibilityPrivate:
		return "private", nil
	default:
		return "", fmt.Errorf("unsupported source visibility %q", visibility)
	}
}

func (c *Client) findNamespace(ctx context.Context, requested string) (apiNamespace, error) {
	var namespace apiNamespace
	err := c.doJSON(ctx, http.MethodGet, "namespace lookup", c.namespaceEndpoint(requested), nil, &namespace)
	if err != nil {
		var apiError *APIError
		if errors.As(err, &apiError) && apiError.StatusCode == http.StatusNotFound {
			return apiNamespace{}, &NamespaceError{Namespace: requested, Message: "exact namespace was not found"}
		}
		return apiNamespace{}, err
	}
	if namespaceFullPath(namespace) != requested {
		return apiNamespace{}, &NamespaceError{
			Namespace: requested,
			Message:   fmt.Sprintf("namespace full_path is %q", namespaceFullPath(namespace)),
		}
	}
	if namespace.ID <= 0 {
		return apiNamespace{}, &NamespaceError{Namespace: requested, Message: "namespace response did not contain a stable id"}
	}
	return namespace, nil
}

func (c *Client) findProject(ctx context.Context, fullPath string) (apiProject, error) {
	var project apiProject
	err := c.doJSON(ctx, http.MethodGet, "project lookup", c.projectEndpoint(fullPath), nil, &project)
	return project, err
}

func (c *Client) createProject(ctx context.Context, name string, namespaceID int64, visibility string) (apiProject, error) {
	payload := map[string]any{
		"name":         name,
		"path":         name,
		"namespace_id": namespaceID,
		"visibility":   visibility,
	}
	var project apiProject
	err := c.doJSON(ctx, http.MethodPost, "project creation", c.endpoint("projects", nil), payload, &project)
	return project, err
}

func isProjectConflict(apiError *APIError) bool {
	if apiError.StatusCode == http.StatusConflict {
		return true
	}
	if apiError.StatusCode != http.StatusBadRequest {
		return false
	}

	message := strings.ToLower(apiError.Message)
	return strings.Contains(message, "has already been taken") &&
		(strings.Contains(message, "name") || strings.Contains(message, "path"))
}

func validateProjectIdentity(project apiProject, namespace apiNamespace, fullPath, name, visibility string) error {
	if project.ID <= 0 {
		return &ProjectIdentityError{Project: fullPath, Message: "project response did not contain a stable id"}
	}
	if strings.TrimSpace(project.PathWithNamespace) != fullPath {
		return &ProjectIdentityError{
			Project: fullPath,
			Message: fmt.Sprintf("path_with_namespace is %q", project.PathWithNamespace),
		}
	}
	if project.Path != "" && project.Path != name {
		return &ProjectIdentityError{
			Project: fullPath,
			Message: fmt.Sprintf("project path is %q", project.Path),
		}
	}
	if project.Namespace.ID > 0 && project.Namespace.ID != namespace.ID {
		return &ProjectIdentityError{Project: fullPath, Message: "project namespace id does not match the configured namespace"}
	}
	if project.Namespace.FullPath != "" && project.Namespace.FullPath != namespaceFullPath(namespace) {
		return &ProjectIdentityError{Project: fullPath, Message: "project namespace path does not match the configured namespace"}
	}
	if strings.TrimSpace(project.Visibility) != visibility {
		return &ProjectIdentityError{
			Project: fullPath,
			Message: fmt.Sprintf("project visibility is %q, expected %q", project.Visibility, visibility),
		}
	}
	return nil
}

func mapTargetProject(project apiProject, namespace apiNamespace, fullPath, visibility string) (provider.TargetRepository, error) {
	pushURL, err := selectPushURL(project)
	if err != nil {
		return provider.TargetRepository{}, &ProjectIdentityError{Project: fullPath, Message: err.Error()}
	}
	return provider.TargetRepository{
		ID:         strconv.FormatInt(project.ID, 10),
		Name:       project.Name,
		FullName:   fullPath,
		Namespace:  namespaceFullPath(namespace),
		Visibility: provider.Visibility(visibility),
		PushURL:    pushURL,
		WebURL:     strings.TrimSpace(project.WebURL),
	}, nil
}

func selectPushURL(project apiProject) (string, error) {
	for _, candidate := range []string{project.HTTPURLToRepo, project.SSHURLToRepo} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		parsed, err := url.Parse(candidate)
		if err != nil {
			return "", fmt.Errorf("project response contains an invalid push URL")
		}
		if parsed.User != nil {
			_, hasPassword := parsed.User.Password()
			if parsed.Scheme != "ssh" || hasPassword {
				return "", fmt.Errorf("project response contains an authenticated push URL")
			}
		}
		if parsed.Host == "" && !strings.Contains(candidate, "@") {
			return "", fmt.Errorf("project response contains an invalid push URL")
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", fmt.Errorf("project response contains a push URL with query or fragment")
		}
		return candidate, nil
	}
	return "", fmt.Errorf("project response is missing a push URL")
}

func namespaceFullPath(namespace apiNamespace) string {
	if strings.TrimSpace(namespace.FullPath) != "" {
		return strings.TrimSpace(namespace.FullPath)
	}
	if namespace.ParentID == 0 && strings.TrimSpace(namespace.Path) != "" {
		return strings.TrimSpace(namespace.Path)
	}
	return ""
}

func (c *Client) endpoint(path string, query url.Values) *url.URL {
	return c.apiBaseURL.ResolveReference(&url.URL{
		Path:     strings.TrimPrefix(path, "/"),
		RawQuery: query.Encode(),
	})
}

func (c *Client) projectEndpoint(fullPath string) *url.URL {
	path := "projects/" + fullPath
	escapedPath := "projects/" + url.PathEscape(fullPath)
	return c.apiBaseURL.ResolveReference(&url.URL{Path: path, RawPath: escapedPath})
}

func (c *Client) namespaceEndpoint(fullPath string) *url.URL {
	path := "namespaces/" + fullPath
	escapedPath := "namespaces/" + url.PathEscape(fullPath)
	return c.apiBaseURL.ResolveReference(&url.URL{Path: path, RawPath: escapedPath})
}

func (c *Client) doJSON(ctx context.Context, method, operation string, endpoint *url.URL, payload any, target any) error {
	var requestBody io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return &APIError{Operation: operation, Message: "could not encode GitLab request"}
		}
		requestBody = bytes.NewReader(data)
	}

	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), requestBody)
	if err != nil {
		return &APIError{Operation: operation, Message: "could not create GitLab request"}
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("PRIVATE-TOKEN", c.token)
	request.Header.Set("User-Agent", userAgent)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.httpClient.Do(request)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return &APIError{Operation: operation, Message: sanitizeMessage(err.Error(), c.token)}
	}
	defer response.Body.Close()

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, err := io.ReadAll(io.LimitReader(response.Body, maxErrorBodySize))
		if err != nil {
			return &APIError{
				Operation:  operation,
				StatusCode: response.StatusCode,
				Message:    "could not read GitLab response body",
			}
		}
		return classifyHTTPError(operation, response.StatusCode, body, c.token)
	}
	if target != nil {
		if err := json.NewDecoder(response.Body).Decode(target); err != nil {
			return &APIError{
				Operation:  operation,
				StatusCode: response.StatusCode,
				Message:    "GitLab returned an invalid JSON response",
			}
		}
	}
	return nil
}

func classifyHTTPError(operation string, statusCode int, body []byte, token string) error {
	message := sanitizeMessage(gitlabErrorMessage(body), token)
	switch statusCode {
	case http.StatusUnauthorized:
		return &AuthenticationError{Operation: operation, StatusCode: statusCode, Message: message}
	case http.StatusForbidden:
		return &PermissionError{Operation: operation, StatusCode: statusCode, Message: message}
	default:
		return &APIError{Operation: operation, StatusCode: statusCode, Message: message}
	}
}

func gitlabErrorMessage(body []byte) string {
	var payload struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Message) == 0 {
		return "GitLab returned an error response"
	}
	var message string
	if err := json.Unmarshal(payload.Message, &message); err == nil && strings.TrimSpace(message) != "" {
		return strings.TrimSpace(message)
	}
	return string(payload.Message)
}

func sanitizeMessage(message, token string) string {
	message = strings.TrimSpace(message)
	if token != "" {
		message = strings.ReplaceAll(message, token, "[REDACTED]")
	}
	if message == "" {
		return "GitLab returned an error response"
	}
	return message
}

type apiNamespace struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	FullPath string `json:"full_path"`
	ParentID int64  `json:"parent_id"`
}

type apiProject struct {
	ID                int64        `json:"id"`
	Name              string       `json:"name"`
	Path              string       `json:"path"`
	PathWithNamespace string       `json:"path_with_namespace"`
	Visibility        string       `json:"visibility"`
	HTTPURLToRepo     string       `json:"http_url_to_repo"`
	SSHURLToRepo      string       `json:"ssh_url_to_repo"`
	WebURL            string       `json:"web_url"`
	Namespace         apiNamespace `json:"namespace"`
}
