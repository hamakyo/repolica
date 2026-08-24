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

// Source discovers provider-neutral repository descriptors.
type Source interface {
	Discover(context.Context) ([]Repository, error)
}
