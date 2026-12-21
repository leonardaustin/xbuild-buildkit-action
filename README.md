# XBuild BuildKit action

Build the Dockerfile in a local directory and load one tagged image into Docker. Push it in a separate step if needed.
**Caching works only on XBuild-managed runners.** Elsewhere the action runs a plain Docker build without the XBuild cache.

```yaml
steps:
  - uses: actions/checkout@v6
  - uses: leonardaustin/xbuild-buildkit-action@<full-commit-sha> # v1.0.0
    with:
      context: .
      tag: app:ci
      platform: linux/amd64
      build-args: |
        XIT_BUILD_SHA=${{ github.sha }}
      labels: |
        org.opencontainers.image.revision=${{ github.sha }}
  - run: docker image inspect app:ci
```

Pin the action by its full 40-character commit SHA, as above; the release notes for each tag give the SHA.
`@v1` also works but moves with each v1 release. This repository will move to the `xit-dev` organisation.
GitHub Actions does not follow repository redirects, so after the move change the owner in `uses:` to `xit-dev`
and keep the same commit SHA.

| Input | Default | Meaning |
| --- | --- | --- |
| `context` | `.` | Directory relative to the workspace, or an absolute path |
| `tag` | `app:ci` | Local image name and tag |
| `platform` | Docker default | One target platform |
| `build-args` | Empty | One `KEY=VALUE` build argument per line |
| `labels` | Empty | One `KEY=VALUE` image label per line |

## Cache behavior

Trusted default-branch runs read and write layers. Same-repository branches and pull requests can read intermediate
layers. **Keep secrets out of the build context, build arguments and image layers.** Forks, excluded workflows and
repositories with caching disabled build cold. Exports are best effort and pause at 5 GiB per repository or
10 GiB per tenant. Cache objects expire after seven days without refresh.

The cache name comes from the workflow, job, image name without tag or digest, and platform.
Changing a tag, label or build argument such as `XIT_BUILD_SHA` keeps the same cache name.
BuildKit checks each layer’s inputs to decide whether it can reuse that layer.

The cache path uses Go 1.26.12 and Buildx 0.38.0. If the helper or builder is unavailable, the action uses
`docker build`. A missing, denied or short-lived grant gives a cold build. A failed cached build retries once
with a fresh builder and no cache credentials. Allow up to 20 minutes per BuildKit solve.

In the build log, `imported` reports whether the cache manifest finished importing. A completed import alone
doesn't prove layer reuse. `cached_steps` counts steps marked cached and `solve_ms` measures elapsed build time in milliseconds.
