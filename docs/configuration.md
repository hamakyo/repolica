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
  cache_dir: data/mirrors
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

The default synchronization interval is `10m`, the default concurrency is `1`,
and the default mirror cache is `data/mirrors` relative to the process working
directory when those optional values are omitted. `check` validates
configuration, `sync` mirrors repositories once or continuously, and `status`
discovers source repositories, reads the exact target project without creating
it, compares branch and tag refs, and reports each target as `healthy`,
`behind`, `diverged`, or `error`.

`sync.cache_dir` must point to persistent writable storage. The service creates
the directory with restrictive permissions and stores only credential-free
bare mirror state there. A restart can therefore reuse the cache safely. In a
container deployment, mount persistent storage at the directory selected by
this field; the Compose example uses `/var/lib/repolica/data/mirrors` through
the default `data/mirrors` path and the image working directory.

Use human-readable output for terminal use:

```bash
repolica status --config repolica.yaml
```

Use `--json` for integrations. A status run exits with code `0` only when all
repository/target pairs are healthy; `behind`, `diverged`, and `error` results
return a non-zero exit code. A missing target project is reported as
`behind`; status never creates a project as a side effect.

Run one synchronization and exit for a manual invocation or a scheduler:

```bash
repolica sync --once --config repolica.yaml
```

Run continuously for the configured interval (the default container command):

```bash
repolica sync --config repolica.yaml
```

The daemon runs once immediately, then waits for each interval. It handles
SIGINT and SIGTERM by cancelling the active Git operation and exiting cleanly;
scheduled runs are serialized so a slow run cannot overlap a later run.

## Container deployment

The repository includes [`examples/docker-compose.yml`](../examples/docker-compose.yml)
and a minimal [`Dockerfile`](../Dockerfile). Set the two token environment
variables, review `examples/repolica.yaml`, and start the single-node service:

```bash
export REPOLICA_GITHUB_TOKEN='...'
export REPOLICA_GITLAB_TOKEN='...'
docker compose -f examples/docker-compose.yml up -d --build
```

The image runs as an unprivileged user, drops Linux capabilities, has no
published ports or application listener, and uses a read-only root filesystem.
Only the configuration bind mount and the named `repolica-data` volume are
writable. Credentials are supplied at runtime through the environment and are
never copied into the image or configuration file.
