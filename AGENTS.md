# Contributor and agent guide

## Scope and workflow

- Name feature branches `feature/<feature-name>` (for example,
  `feature/raw-image-uploads`), using a short kebab-case feature name. The
  GitHub container workflow automatically builds branches matching `feature/**`;
  branches outside that pattern do not trigger automatic feature builds.
  Never implement features directly on `main`. Check the branch and worktree
  before editing; preserve unrelated or uncommitted changes.
- Keep changes focused. Fix the underlying issue without unrelated refactoring,
  new configuration or unnecessary abstractions.
- Do not commit, push, publish images or deploy unless requested.
- Never commit credentials, local camera samples, generated test photographs,
  databases or environment files. Do not delete user samples or generated
  deliverables during cleanup.

## Repository layout

- `api/` is the main Go module. Run its Go commands from that directory.
- `api/cmd/photo` wires the HTTP service; `api/cmd/resize` handles queued image
  processing; `api/cmd/face` and `api/cmd/facecron` handle face processing.
- `api/internal/handler` owns HTTP handlers and their configuration.
- `api/internal/storage` owns blob storage adapters and the `BlobStore`
  interface. `blobemu/` is a separate Go module.
- `api/internal/models`, `exif`, `rawimage` and `telemetry` contain shared domain,
  metadata, format validation and observability code.
- Deployment changes may require updates to Docker Compose, Kubernetes, Helm,
  Azure Bicep and GitHub Actions. Update only the affected definitions.
- Container tags follow the shared [GHCR policy](testing.md#ghcr-image-tagging-policy):
  only main moves `latest`, stable Git release tags publish semver versions,
  feature builds use branch/SHA tags, and PRs must never publish. Preserve
  digest-pinned backend deployments and immutable-by-convention release tags.
- The SPA lives in a separate repository; do not assume permission to change it.

## Deployment topology

The solution targets both Azure and local Kubernetes:

| Environment | Location | Blob storage | Blob-created event delivery |
|---|---|---|---|
| Azure staging | One Azure region | Azure Blob Storage | Azure Event Grid |
| Azure production | A different Azure region from staging | Azure Blob Storage | Azure Event Grid |
| Local Kubernetes | Talos K8s cluster on `cb-ubuntu-pc` | `blobEmu` container | RabbitMQ |

Locally, `blobEmu` replaces Azure Blob Storage and publishes blob-created
events to RabbitMQ in place of Azure Event Grid. This is a separate deployment
target, not the Azure staging environment. Preserve storage and event contracts
across both targets; do not introduce Azure-only assumptions into shared code.
Keep environment-specific endpoints and credentials in deployment configuration.
See [Kubernetes deployment and event flow](k8s.md) for the local architecture.

## Go coding standards

- Follow Effective Go, existing package conventions and `gofmt`. Use the Go
  version declared by the relevant module, not a separately hardcoded version.
- Prefer standard-library functions and existing shared helpers. Avoid
  one-line forwarding layers and premature interfaces.
- Keep service entry points focused on configuration, dependency construction,
  routing, telemetry and lifecycle. Inject dependencies into handlers.
- Access blobs through `storage.BlobStore`; keep Azure SDK implementation
  details in the storage adapter. Configure storage URLs once at construction.
  Keep adapters and `MockBlobStore` consistent when changing the interface.
- Use named, typed request/response/event structs and preserve JSON wire
  compatibility. Follow Go initialisms such as `ID`, `API` and `URL`.
- Wrap returned errors with useful operation context using
  `fmt.Errorf("operation: %w", err)`. Log at the handling boundary rather than
  logging and returning the same error at every layer.
- Use structured `log/slog` logging, request contexts and existing OpenTelemetry
  tracers. Reuse `telemetry.SetupLogger` and `storage.NewBlobStore`.
- Return immediately after writing HTTP errors. Never terminate the process
  from a request handler. Keep authentication failures explicit.
- Preserve request cancellation, graceful shutdown, telemetry flushing and
  resource cleanup. Close streams and remove owned temporary files on errors
  as well as success.
- Bound upload bodies, image allocations and expensive concurrency. A multipart
  memory threshold is not a request-size limit. Avoid redundant full-file
  copies and full image decodes merely to obtain dimensions.
- Preserve existing queue acknowledgement behavior unless explicitly changing
  the delivery contract; document permanent errors and retry implications.

## Validation

- Add a few behavioral tests for the changed behavior and its important failure
  paths. Prefer existing test files and injected `storage.MockBlobStore`.
  Do not test standard-library behavior or inflate coverage with trivial tests.
- Run the smallest relevant package set first. For upload/resize changes:

  ```bash
  cd api
  go test ./internal/rawimage ./internal/handler ./internal/utils ./cmd/resize
  go vet ./internal/rawimage ./internal/handler ./internal/utils ./cmd/resize
  ```

- Use `go test -race` on affected concurrent code when supported. Broader Go
  tests should be selected with awareness of native face dependencies; the
  backend workflow documents its current package selection.
- Run `gofmt` on changed Go files and `git diff --check` before handing off.
  Do not install dependencies until a manifest change or missing-tool/package
  failure requires it.
- For RAW behavior, follow [native sample tests](testing.md#raw-conversion-tests).
  Personal samples stay outside git and Docker build contexts; mount them
  read-only. Report skipped tests and runtime limitations honestly.
- Build resize using `Dockerfile-resize`, which packages LibRaw executables;
  other static services use `Dockerfile`. Go remains CGO-independent for RAW.
  Verify actual output bytes, dimensions, orientation, metadata and measured
  resource limits rather than only checking for a successful ACK.
- For affected deployment files, use `helm lint`, `helm template`,
  `docker compose config --quiet`, Bicep compilation or `actionlint` as
  applicable. Do not deploy as a substitute for local validation.

## Documentation

Update directly related API, testing and deployment documentation with behavior
changes. Keep this guide short and actionable rather than copying historical
refactoring notes:

- [Go best-practice rationale](go-best-practices.md)
- [Go improvement history](go-code-improvements.md)
- [API behavior](api.md)
- [Testing and RAW samples](testing.md)
- [Kubernetes/runtime requirements](k8s.md)

Historical notes can be stale; verify current signatures and behavior against
the code before relying on them.
