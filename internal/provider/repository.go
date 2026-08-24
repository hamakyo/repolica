package provider

import "context"

// Visibility is the provider-neutral visibility classification used by
// source and target adapters.
type Visibility string

const (
	VisibilityPublic  Visibility = "public"
	VisibilityPrivate Visibility = "private"
)

// Repository is the provider-neutral repository descriptor consumed by the
// planner and mirror engine. FetchURL is deliberately an unauthenticated
// provider URL; adapters and transport layers must supply credentials through
// their own mechanisms rather than persisting them in this descriptor.
type Repository struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	FullName   string     `json:"full_name"`
	Owner      string     `json:"owner"`
	Visibility Visibility `json:"visibility"`
	FetchURL   string     `json:"fetch_url"`
	WebURL     string     `json:"web_url"`
}

// TargetRepository is the provider-neutral descriptor returned after a
// target adapter has ensured a destination repository exists. PushURL is an
// unauthenticated URL; transport code supplies credentials separately.
type TargetRepository struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	FullName   string     `json:"full_name"`
	Namespace  string     `json:"namespace"`
	Visibility Visibility `json:"visibility"`
	PushURL    string     `json:"push_url"`
	WebURL     string     `json:"web_url"`
}

// Source discovers provider-neutral repository descriptors.
type Source interface {
	Discover(context.Context) ([]Repository, error)
}

// Target ensures a provider-neutral source repository has a corresponding
// destination repository.
type Target interface {
	EnsureRepository(context.Context, Repository) (TargetRepository, error)
}

// RepositoryLookup reads the corresponding target repository without
// creating or mutating it. Status and verification commands use this
// capability so an absent target can be reported instead of provisioned.
type RepositoryLookup interface {
	LookupRepository(context.Context, Repository) (TargetRepository, error)
}
