# Changelog

All notable changes to the webhook-dispatcher project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/),
and this project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- **SSRF Protection**: Added hostname and IP validation at webhook registration time (`internal/ssrf/validation.go`). Blocks localhost, private IPs, link-local addresses, documentation ranges, and TEST-NET ranges. Implements delivery-time DNS validation via `secureDialer()` in `internal/worker/delivery.go` to prevent DNS rebinding attacks.
- **Redirect Blocking**: HTTP client `CheckRedirect` set to return `http.ErrUseLastResponse`, so 3xx responses are never followed and are classified as permanent failures. Prevents SSRF via redirect chains.
- **Multi-Tenant Isolation**: Endpoints and deliveries are scoped per-user via `user_id`. `DELETE /webhooks/{id}` returns 404 for endpoints owned by another user. `GET /webhooks` lists only the authenticated user's endpoints.
- **`POST /webhooks/{id}/test` endpoint**: New endpoint that creates a test delivery for a registered endpoint, bypassing subscription checks. Used to validate webhook configuration without sending actual events. Returns 202 with `status: "queued"` and `delivery_id`.
- **DNS Check on Dial**: The worker's HTTP client resolves DNS at connection time via `net.DefaultResolver.LookupIP()` and validates all resolved IPs against blocked ranges before connecting. Each IP is validated via `ssrf.ValidateIP()` before dialing.
- **PostgreSQL logical database consolidation**: Dispatcher now uses a logical database named `webhook_dispatcher` inside the existing `bookmarks-api-db-1` container instead of running a dedicated Postgres container. Reduces resource overhead and simplifies backups.
- **Localhost-only port binding**: All services (Dispatcher HTTP on `127.0.0.1:8082`, Redis on `127.0.0.1:6379`) bind to localhost only to prevent public exposure. Prevents the kind of Redis exposure that triggered a Hetzner abuse report.
- **Network security via Docker bridge**: All components run on the `bookmarks-api_default` Docker network. Internal communication uses Docker internal DNS (`bookmarks-api-db-1`, `webhook-dispatcher-dispatcher-1`) instead of host networking fragile features like `host.docker.internal`.

### Changed

- **README.md**: Updated to reflect current architecture including SSRF protection, redirect blocking, multi-tenant isolation, and `POST /webhooks/{id}/test` endpoint. Updated Stack section with localhost-only port binding note.
- **docs/architecture.md**: Added SSRF Protection section detailing registration-time and delivery-time validation, IP range blocking, and redirect blocking. Added multi-tenant isolation note in Nuntix Ecosystem Integration. Updated delivery state machine classification to document 3xx handling. Added component notes about SSRF and redirect blocking.
- **docs/scope.md**: Added SSRF Protection (V1.1) to In Scope, including scheme validation, hostname blocking, IP resolution validation at registration and delivery time. Updated Network Security to emphasize localhost-only port binding. Added SSRF protection details to Out of Scope (moved beyond simple scheme validation).
- **Deployment configuration**: Docker Compose now maps Dispatcher port to `127.0.0.1:8082:8080` and Redis to `127.0.0.1:6379:6379` to enforce localhost-only binding. Updated `.env.example` comments to reflect production best practices.

### Fixed

- (none listed in this unreleased version)