# Configuration

Repolica reads a YAML file with `repolica check --config path/to/repolica.yaml`.
The repository contains a complete example at [`examples/repolica.yaml`](../examples/repolica.yaml).

The v0.1 configuration has one GitHub source (a user account or an
organization) and one or more GitLab Self-Managed targets:

```yaml
source:
  provider: github
  owner: hamakyo
  token_env: REPOLICA_GITHUB_TOKEN

targets:
  - name: home-gitlab
    provider: gitlab
    url: https://gitlab.example.com
    namespace: hamakyo
    token_env: REPOLICA_GITLAB_TOKEN

sync:
  interval: 10m
  concurrency: 2
  prune: true
  verify: true
```

For an organization source, replace `owner` with `organization`:

```yaml
source:
  provider: github
  organization: my-organization
  token_env: REPOLICA_GITHUB_TOKEN
```

`token_env` is the name of an environment variable, not the token itself.
For example, provide credentials at runtime with:

```bash
export REPOLICA_GITHUB_TOKEN='...'
export REPOLICA_GITLAB_TOKEN='...'
repolica check --config examples/repolica.yaml
```

Configuration validation checks the variable names but does not require the
variables to be present. Token values are resolved only by an adapter when it
needs to make an authenticated request, and are not included in configuration
output or validation errors.

The default synchronization interval is `10m` and the default concurrency is
`1` when those optional values are omitted. `check` validates configuration,
and `status` discovers source repositories, reads the exact target project
without creating it, compares branch and tag refs, and reports each target as
`healthy`, `behind`, `diverged`, or `error`.

Use human-readable output for terminal use:

```bash
repolica status --config repolica.yaml
```

Use `--json` for integrations. A status run exits with code `0` only when all
repository/target pairs are healthy; `behind`, `diverged`, and `error` results
return a non-zero exit code. A missing target project is reported as
`behind`; status never creates a project as a side effect.
