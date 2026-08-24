# v0.1 live acceptance test

The repository contains an opt-in end-to-end test for the v0.1 contract. It
executes the public CLI path against a real GitHub account and a real GitLab
Self-Managed instance:

1. discover one public and one private GitHub repository;
2. confirm both corresponding GitLab projects are missing;
3. run `repolica check` and `repolica sync --once`;
4. verify that GitLab projects are created and refs are synchronized; and
5. run `repolica status --json` and require every result to be `healthy`.

The test is skipped by ordinary `go test ./...` runs. It creates GitLab
projects and is intentionally not a GitHub-hosted CI job because a GitLab
Self-Managed endpoint may be private or reachable only from the operator's
network.

## Fixtures and permissions

Use two dedicated GitHub repositories owned by the configured account: one
public and one private. Both repositories must contain the expected branch and
tag. The defaults are `main` and `e2e-v1`; override them with
`REPOLICA_E2E_EXPECTED_BRANCH` and `REPOLICA_E2E_EXPECTED_TAG` when needed.

The configured GitLab namespace must already exist and must not contain
projects with either source repository name. The test does not delete projects
after a successful run, so remove only those two test projects before rerunning
the auto-provisioning check.

The GitHub token needs read access to both repositories. The GitLab token needs
API permission to create/read projects and repository write permission for the
Git push performed by the mirror engine.

## Run

Set credentials only in the shell environment; never place token values in the
generated YAML file or in the repository:

```bash
export REPOLICA_E2E=1
export REPOLICA_E2E_GITHUB_TOKEN='...'
export REPOLICA_E2E_GITLAB_TOKEN='...'
export REPOLICA_E2E_GITHUB_OWNER='your-github-owner'
export REPOLICA_E2E_GITHUB_PUBLIC_REPOSITORY='repolica-e2e-public'
export REPOLICA_E2E_GITHUB_PRIVATE_REPOSITORY='repolica-e2e-private'
export REPOLICA_E2E_GITLAB_URL='https://gitlab.example.com'
export REPOLICA_E2E_GITLAB_NAMESPACE='repolica-e2e'

go test -run '^TestLiveReplicationE2E$' -v ./cmd/repolica
```

The test writes its temporary configuration and credential-free mirror cache
under Go's temporary test directory. It also checks that CLI output and
provider errors do not contain either configured token.

Failure isolation is covered by the deterministic replication and mirror
tests, while this live test validates the provider-to-provider acceptance path
and the CLI's observable status result.
