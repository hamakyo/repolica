// Package github implements repository discovery through the GitHub REST API.
// GitHub API response types stay in this package; callers receive only
// provider-neutral provider.Repository values.
package github

import (
	"context"
	"encoding/json"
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
	defaultAPIBaseURL = "https://api.github.com/"
	githubAPIVersion  = "2022-11-28"
	userAgent         = "repolica/0.1"
	pageSize          = 100
	maxErrorBodySize  = 64 * 1024
)

// AuthenticationError indicates that the configured GitHub credentials were
// missing or rejected. It is intentionally separate from APIError so callers
// can distinguish credential remediation from provider/API failures.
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
		return fmt.Sprintf("github authentication failed during %s (HTTP %d): %s", e.Operation, e.StatusCode, message)
	}
	return fmt.Sprintf("github authentication failed during %s: %s", e.Operation, message)
}

// APIError indicates a non-authentication HTTP or response failure from
// GitHub. The response body is reduced to GitHub's message field and never
// included wholesale in the error.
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
		return fmt.Sprintf("github API request failed during %s (HTTP %d): %s", e.Operation, e.StatusCode, message)
	}
	return fmt.Sprintf("github API request failed during %s: %s", e.Operation, message)
}

// TransportError indicates that the HTTP request could not be completed.
// Its message is sanitized before being stored so a custom HTTP transport
// cannot accidentally put a token into a returned error.
type TransportError struct {
	Operation string
	Message   string
}

func (e *TransportError) Error() string {
	return fmt.Sprintf("github transport failed during %s: %s", e.Operation, e.Message)
}

// RepositoryError indicates that one repository response could not be mapped
// to the provider-neutral descriptor.
type RepositoryError struct {
	Repository string
	Message    string
}

func (e *RepositoryError) Error() string {
	if e.Repository == "" {
		return fmt.Sprintf("github repository mapping failed: %s", e.Message)
	}
	return fmt.Sprintf("github repository %q mapping failed: %s", e.Repository, e.Message)
}

// Client is a small authenticated GitHub REST client. The token is kept only
// in memory and is sent in the Authorization header; it is never added to a
// URL or a provider.Repository descriptor.
type Client struct {
	baseURL    *url.URL
	httpClient *http.Client
	token      string
}

// NewClient creates a client for github.com using an already-resolved token.
func NewClient(token string, httpClient *http.Client) (*Client, error) {
	return NewClientWithBaseURL(defaultAPIBaseURL, token, httpClient)
}

// NewClientWithBaseURL creates a client for a GitHub-compatible API endpoint.
// The base URL constructor is useful for GitHub Enterprise and deterministic
// tests; it accepts only HTTP(S) URLs without credentials, query, or fragment.
func NewClientWithBaseURL(rawBaseURL, token string, httpClient *http.Client) (*Client, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, &AuthenticationError{
			Operation: "client configuration",
			Message:   "GitHub token is empty",
		}
	}

	baseURL, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return nil, fmt.Errorf("invalid GitHub API base URL: %w", err)
	}
	if baseURL.Scheme != "http" && baseURL.Scheme != "https" {
		return nil, fmt.Errorf("GitHub API base URL must use http or https")
	}
	if baseURL.Host == "" {
		return nil, fmt.Errorf("GitHub API base URL must include a host")
	}
	if baseURL.User != nil {
		return nil, fmt.Errorf("GitHub API base URL must not contain username or password information")
	}
	if baseURL.RawQuery != "" || baseURL.Fragment != "" {
		return nil, fmt.Errorf("GitHub API base URL must not contain a query or fragment")
	}
	if !strings.HasSuffix(baseURL.Path, "/") {
		baseURL.Path += "/"
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	return &Client{
		baseURL:    baseURL,
		httpClient: httpClient,
		token:      token,
	}, nil
}

// Source discovers repositories for either the authenticated user or one
// configured organization.
type Source struct {
	client       *Client
	owner        string
	organization string
	filter       config.RepositoryFilter
}

// NewSource resolves the token named by source.TokenEnv and creates an
// authenticated GitHub source. The token value is not retained by the config
// object and is not included in any returned configuration error.
func NewSource(source config.SourceConfig, filter config.RepositoryFilter, httpClient *http.Client) (*Source, error) {
	if _, _, err := sourceScope(source); err != nil {
		return nil, err
	}
	token, err := source.Token()
	if err != nil {
		return nil, &AuthenticationError{
			Operation: "source configuration",
			Message:   err.Error(),
		}
	}
	client, err := NewClient(token, httpClient)
	if err != nil {
		return nil, err
	}
	return NewSourceWithClient(source, filter, client)
}

// NewSourceWithClient creates a source with an already-configured client.
// It keeps client injection separate from source configuration so discovery
// can be tested without external network access.
func NewSourceWithClient(source config.SourceConfig, filter config.RepositoryFilter, client *Client) (*Source, error) {
	if client == nil {
		return nil, fmt.Errorf("github source requires a non-nil client")
	}

	owner, organization, err := sourceScope(source)
	if err != nil {
		return nil, err
	}

	return &Source{
		client:       client,
		owner:        owner,
		organization: organization,
		filter:       filter,
	}, nil
}

func sourceScope(source config.SourceConfig) (owner, organization string, err error) {
	if strings.ToLower(strings.TrimSpace(source.Provider)) != config.ProviderGitHub {
		return "", "", fmt.Errorf("github source requires provider %q", config.ProviderGitHub)
	}

	owner = strings.TrimSpace(source.Owner)
	organization = strings.TrimSpace(source.Organization)
	if owner == "" && organization == "" {
		return "", "", fmt.Errorf("github source requires source.owner or source.organization")
	}
	if owner != "" && organization != "" {
		return "", "", fmt.Errorf("github source cannot configure both source.owner and source.organization")
	}
	return owner, organization, nil
}

// Discover returns all accessible repositories from the configured user or
// organization, applying visibility and include/exclude filters while
// preserving GitHub's response order.
func (s *Source) Discover(ctx context.Context) ([]provider.Repository, error) {
	nextURL := s.initialURL()
	discovered := make([]provider.Repository, 0)

	for nextURL != nil {
		var response []apiRepository
		next, err := s.client.getJSON(ctx, "repository discovery", nextURL, &response)
		if err != nil {
			return nil, err
		}

		for _, raw := range response {
			repository, err := mapRepository(raw)
			if err != nil {
				return nil, &RepositoryError{
					Repository: repositoryIdentity(raw),
					Message:    err.Error(),
				}
			}
			if s.owner != "" && !strings.EqualFold(repository.Owner, s.owner) {
				continue
			}
			if !matchesFilter(repository, s.filter) {
				continue
			}
			discovered = append(discovered, repository)
		}

		nextURL, err = s.nextPageURL(next, len(response), nextURL)
		if err != nil {
			return nil, err
		}
	}

	return discovered, nil
}

func (s *Source) initialURL() *url.URL {
	path := "user/repos"
	query := url.Values{
		"page":     {"1"},
		"per_page": {strconv.Itoa(pageSize)},
	}
	if s.organization != "" {
		path = "orgs/" + url.PathEscape(s.organization) + "/repos"
		query.Set("type", "all")
	} else {
		query.Set("affiliation", "owner")
		query.Set("visibility", "all")
	}
	return s.client.baseURL.ResolveReference(&url.URL{Path: path, RawQuery: query.Encode()})
}

func (s *Source) nextPageURL(linkURL *url.URL, itemCount int, currentURL *url.URL) (*url.URL, error) {
	if linkURL != nil {
		return linkURL, nil
	}
	if itemCount < pageSize {
		return nil, nil
	}

	nextURL := *currentURL
	query := nextURL.Query()
	page, err := strconv.Atoi(query.Get("page"))
	if err != nil || page < 1 {
		return nil, &APIError{
			Operation: "repository discovery pagination",
			Message:   "GitHub response did not contain a valid page number",
		}
	}
	query.Set("page", strconv.Itoa(page+1))
	nextURL.RawQuery = query.Encode()
	return &nextURL, nil
}

func (c *Client) getJSON(ctx context.Context, operation string, endpoint *url.URL, target any) (*url.URL, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, &TransportError{Operation: operation, Message: sanitizeMessage(err.Error(), c.token)}
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	request.Header.Set("User-Agent", userAgent)

	response, err := c.httpClient.Do(request)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, &TransportError{Operation: operation, Message: sanitizeMessage(err.Error(), c.token)}
	}
	defer response.Body.Close()

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, err := io.ReadAll(io.LimitReader(response.Body, maxErrorBodySize))
		if err != nil {
			return nil, &APIError{
				Operation:  operation,
				StatusCode: response.StatusCode,
				Message:    "could not read GitHub response body",
			}
		}
		return nil, classifyHTTPError(operation, response.StatusCode, body, c.token)
	}
	if err := json.NewDecoder(response.Body).Decode(target); err != nil {
		return nil, &APIError{
			Operation:  operation,
			StatusCode: response.StatusCode,
			Message:    "GitHub returned an invalid JSON response",
		}
	}

	return c.nextLink(response.Header.Get("Link"))
}

func (c *Client) nextLink(header string) (*url.URL, error) {
	for _, entry := range strings.Split(header, ",") {
		parts := strings.Split(entry, ";")
		if len(parts) < 2 {
			continue
		}
		relation := ""
		for _, parameter := range parts[1:] {
			parameter = strings.TrimSpace(parameter)
			if strings.HasPrefix(parameter, "rel=") {
				relation = strings.Trim(strings.TrimPrefix(parameter, "rel="), `"`)
				break
			}
		}
		if !containsRelation(relation, "next") {
			continue
		}

		rawURL := strings.TrimSpace(strings.Trim(parts[0], "<>"))
		nextURL, err := url.Parse(rawURL)
		if err != nil {
			return nil, &APIError{Operation: "repository discovery pagination", Message: "GitHub returned an invalid next-page URL"}
		}
		if !nextURL.IsAbs() {
			nextURL = c.baseURL.ResolveReference(nextURL)
		}
		if nextURL.Scheme != c.baseURL.Scheme || nextURL.Host != c.baseURL.Host || nextURL.User != nil {
			return nil, &APIError{Operation: "repository discovery pagination", Message: "GitHub returned a next-page URL for an unexpected host"}
		}
		return nextURL, nil
	}
	return nil, nil
}

func classifyHTTPError(operation string, statusCode int, body []byte, token string) error {
	message := githubErrorMessage(body)
	message = sanitizeMessage(message, token)
	if statusCode == http.StatusUnauthorized || strings.EqualFold(message, "Bad credentials") {
		return &AuthenticationError{Operation: operation, StatusCode: statusCode, Message: message}
	}
	return &APIError{Operation: operation, StatusCode: statusCode, Message: message}
}

func githubErrorMessage(body []byte) string {
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && strings.TrimSpace(payload.Message) != "" {
		return strings.TrimSpace(payload.Message)
	}
	return "GitHub returned an error response"
}

func mapRepository(raw apiRepository) (provider.Repository, error) {
	if raw.ID <= 0 {
		return provider.Repository{}, fmt.Errorf("repository response is missing a stable id")
	}
	name := strings.TrimSpace(raw.Name)
	if name == "" {
		return provider.Repository{}, fmt.Errorf("repository response is missing a name")
	}

	owner := strings.TrimSpace(raw.Owner.Login)
	fullName := strings.TrimSpace(raw.FullName)
	if owner == "" && fullName != "" {
		owner = strings.SplitN(fullName, "/", 2)[0]
	}
	if fullName == "" && owner != "" {
		fullName = owner + "/" + name
	}
	fetchURL, err := selectFetchURL(raw)
	if err != nil {
		return provider.Repository{}, err
	}

	visibility := provider.VisibilityPublic
	if raw.Private || strings.EqualFold(raw.Visibility, string(provider.VisibilityPrivate)) || strings.EqualFold(raw.Visibility, "internal") {
		visibility = provider.VisibilityPrivate
	}
	return provider.Repository{
		ID:         strconv.FormatInt(raw.ID, 10),
		Name:       name,
		FullName:   fullName,
		Owner:      owner,
		Visibility: visibility,
		FetchURL:   fetchURL,
		WebURL:     strings.TrimSpace(raw.HTMLURL),
	}, nil
}

func selectFetchURL(raw apiRepository) (string, error) {
	for _, candidate := range []string{raw.CloneURL, raw.GitURL, raw.SSHURL} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		parsed, err := url.Parse(candidate)
		if err != nil {
			return "", fmt.Errorf("repository response contains an invalid fetch URL")
		}
		if parsed.User != nil {
			_, hasPassword := parsed.User.Password()
			if parsed.Scheme != "ssh" || hasPassword {
				return "", fmt.Errorf("repository response contains an invalid fetch URL")
			}
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", fmt.Errorf("repository response contains an invalid fetch URL")
		}
		// GitHub exposes SSH URLs in scp-like form (git@host:owner/repo.git),
		// which net/url intentionally does not parse as a conventional URL.
		if parsed.Host == "" && !strings.Contains(candidate, "@") {
			return "", fmt.Errorf("repository response contains an invalid fetch URL")
		}
		return candidate, nil
	}
	return "", fmt.Errorf("repository response is missing a fetch URL")
}

func repositoryIdentity(raw apiRepository) string {
	if strings.TrimSpace(raw.FullName) != "" {
		return strings.TrimSpace(raw.FullName)
	}
	if strings.TrimSpace(raw.Name) != "" {
		return strings.TrimSpace(raw.Name)
	}
	if raw.ID > 0 {
		return strconv.FormatInt(raw.ID, 10)
	}
	return "unknown"
}

func matchesFilter(repository provider.Repository, filter config.RepositoryFilter) bool {
	if len(filter.Visibility) > 0 {
		matched := false
		for _, visibility := range filter.Visibility {
			if string(visibility) == string(repository.Visibility) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, name := range filter.Exclude {
		if repositoryMatchesName(repository, name) {
			return false
		}
	}
	if len(filter.Include) == 0 {
		return true
	}
	for _, name := range filter.Include {
		if repositoryMatchesName(repository, name) {
			return true
		}
	}
	return false
}

func repositoryMatchesName(repository provider.Repository, name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && (name == repository.Name || name == repository.FullName)
}

func containsRelation(relations, wanted string) bool {
	for _, relation := range strings.Fields(relations) {
		if relation == wanted {
			return true
		}
	}
	return false
}

func sanitizeMessage(message, token string) string {
	message = strings.TrimSpace(message)
	if token != "" {
		message = strings.ReplaceAll(message, token, "[REDACTED]")
	}
	if message == "" {
		return "GitHub returned an error response"
	}
	return message
}

type apiRepository struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	FullName   string   `json:"full_name"`
	Private    bool     `json:"private"`
	Visibility string   `json:"visibility"`
	Owner      apiOwner `json:"owner"`
	CloneURL   string   `json:"clone_url"`
	GitURL     string   `json:"git_url"`
	SSHURL     string   `json:"ssh_url"`
	HTMLURL    string   `json:"html_url"`
}

type apiOwner struct {
	Login string `json:"login"`
}
