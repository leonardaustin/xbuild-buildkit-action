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
| `platform` | Docker default | Optional target platform, such as `linux/amd64` |
| `build-args` | Empty | One `KEY=VALUE` build argument per line |
| `labels` | Empty | One `KEY=VALUE` image label per line |

## Do I need `docker/setup-buildx-action`?

No. xBuild runners already include Buildx 0.38.0, and this action starts its own BuildKit builder for each cached build.
It never uses a builder made by `docker/setup-buildx-action`, so that builder's settings don't apply here.

If another step needs `docker/setup-buildx-action`, leave out its `version` input or set it to `v0.38.0`.
With any other Buildx version, this action runs a plain Docker build without the xBuild cache and says so in the job log.

## Cache behavior

Trusted default-branch runs read and write layers. Same-repository branches and pull requests can read intermediate
layers. **Keep secrets out of the build context, build arguments and image layers.** Forks, excluded workflows and
repositories with caching disabled build cold. By default, saves pause at 25 GiB per repository or
50 GiB per workspace. Cache objects expire after seven days without refresh. Saving resumes when usage
falls below both limits. The job log warns when the cache is full, a check fails or a cached build
needs a cold retry. Notices explain restrictions from settings, branches, forks and workflow events.

x64 and arm64 builds use separate caches. If you omit `platform`, Docker uses its default and the cache names
use the runner's platform (`linux/amd64` or `linux/arm64`).

Each build uses two caches. One is named from the workflow, job, image name without tag or digest, and platform.
The other leaves out the job, so a pull request can reuse layers that a differently named job wrote on the default branch.
If several jobs in a workflow build the same image name and platform, the last one to finish replaces the shared cache.
Give different images different names to keep their shared caches apart; the default `tag` is the same for every job.
Changing a tag, label or build argument such as `XIT_BUILD_SHA` keeps the same cache names.
BuildKit checks each layer’s inputs to decide whether it can reuse that layer.

The cache path uses Buildx 0.38.0 and a prebuilt helper for Linux amd64 or arm64. Runners don't need Go.
The action verifies the helper's SHA-256 before running it. If verification fails or the helper or builder
is unavailable, the action uses `docker build`. A missing, denied or short-lived grant gives a cold build.
A failed cached build retries once with a fresh builder and no cache credentials. Allow up to 20 minutes
per BuildKit solve.

In the build log, `imported=true` means Docker finished reading a cache manifest. That alone
doesn't mean Docker reused any steps. Check `cached_steps` to see how many steps BuildKit
marked as cached. The `solve_ms` value measures elapsed build time in milliseconds.

## Rebuilding the helper

Run `./build-helper.sh` from the repository root to rebuild both binaries and `bin/SHA256SUMS` with Go 1.26.12.
Pass an output directory (for example, `./build-helper.sh /tmp/helpers`) to leave `bin/` untouched.
