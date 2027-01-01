---
title: mnemos — Agent context
---

## What this repo is

mnemos is shared, cloud-persistent memory for coding agents. The core system is a Go
REST server backed by TiDB/MySQL, plus four agent integrations, a standalone CLI,
and a small Astro site.

## Cross-repo relationship: `mem9` and `mem9-node`

- `mem9-node` is a sibling repository at `../mem9-node`. It is not a directory inside this repo.
- `dashboard/app` in this repo is the frontend half of the dashboard product. In day-to-day discussion, "the dashboard backend" usually refers to code in `mem9-node`, especially `apps/api` and `apps/worker`.
- `dashboard/app/src/api/analysis-client.ts` calls `mem9-node` endpoints for `v1/analysis-jobs`, `v1/deep-analysis/*`, and taxonomy/deep-analysis workflows.
- `mem9-node/apps/api/src/mem9-source.service.ts` depends on this repo's Go API as the mem9 source of truth. Its `MEM9_SOURCE_API_BASE_URL` defaults to `http://127.0.0.1:8080/v1alpha2/mem9s`.
- `dashboard/app/src/api/provider-http.ts` still sends the dashboard's standard `/your-memory/api/...` data requests to this repo's Go server (`/v1alpha2/mem9s/...`) using `X-API-Key` and `X-Mnemo-Agent-Id`.
- When a task touches dashboard UI and backend behavior together, inspect both repos before assuming the implementation belongs only under `server/` in this repo.

## High-level modules

| Path                 | Role                                                         |
| -------------------- | ------------------------------------------------------------ |
| `server/`            | Go API server, business logic, TiDB SQL, tenant provisioning, runtime usage |
| `cli/`               | Standalone Go CLI for exercising mnemo-server endpoints      |
| `dashboard/app/`     | React dashboard SPA; frontend half of the dashboard product  |
| `openclaw-plugin/`   | OpenClaw memory plugin (`kind: "memory"`)                    |
| `opencode-plugin/`   | OpenCode plugin (`@mem9/opencode`)                           |
| `claude-plugin/`     | Claude Code plugin (hooks + skills)                          |
| `codex-plugin/`      | Codex plugin (hooks + `$mem9:*` skills)                       |
| `.kimi-plugin/`       | Kimi Code plugin (hooks + skills)                             |
| `dsh-plugin/`   | DeepSeek Harness DSH/Cordis bundle                            |
| `docs/design/`       | Architecture/proposal notes and design drafts                |
| `site/`              | Astro static site — deployed to Netlify from `main` branch   |
| `e2e/`               | Live end-to-end scripts against a running server             |
| `benchmark/MR-NIAH/` | Benchmark harness for OpenClaw memory evaluation             |

## Commands

```bash
# Go server build / verify
make build
make vet
make test
make test-integration
MNEMO_DSN="user:pass@tcp(host:4000)/db?parseTime=true" make dev

# Single Go test
cd server && go test -race -count=1 -run TestFunctionName ./internal/service/

# TypeScript plugin verification
cd openclaw-plugin && npm test
cd openclaw-plugin && npm run typecheck
cd opencode-plugin && pnpm test
cd opencode-plugin && pnpm run typecheck
pnpm --dir codex-plugin test
pnpm --dir codex-plugin typecheck
pnpm --dir dsh-plugin test
pnpm --dir dsh-plugin typecheck

# Kimi Code plugin verification
for f in .kimi-plugin/hooks/*.sh; do bash -n "$f"; done
for f in .kimi-plugin/hooks/lib/*.mjs; do node --check "$f"; done
bash .kimi-plugin/hooks/smoke.test.sh

# Site dev/build
cd site && npm run dev
cd site && npm run build

# CLI build
cd cli && go build -o mnemo .

# Run server locally (also needs MNEMO_SPACE_CREDENTIAL_KEYRING_FILE and
# MNEMO_ENCRYPT_WRITE_FORMAT=enc_v1; see "Create A Keyring" in README.md)
cd server && MNEMO_ENV=development MNEMO_DSN="user:pass@tcp(host:4000)/db?parseTime=true" go run ./cmd/mnemo-server
# Run server locally with auto-restart on server code changes
MNEMO_DSN="user:pass@tcp(host:4000)/db?parseTime=true" make dev
```

## Global conventions

- Architecture is strict `handler -> service -> repository`; plugins always call the HTTP API.
- No ORM. Server SQL is raw `database/sql` with parameter placeholders only.
- `embed.New()` and `llm.New()` may return `nil`; callers must branch correctly.
- Vector and keyword search each fetch `limit * 3` before RRF merge.
- `INSERT ... ON DUPLICATE KEY UPDATE` is the expected upsert pattern.
- Atomic version bump happens in SQL: `SET version = version + 1`.
- `X-Mnemo-Agent-Id` is the per-agent identity header for memory requests.
- Legacy API metering uses `MNEMO_METERING_*`; runtime usage quota and console metering use `MNEMO_RUNTIME_USAGE_*` and do not use `MNEMO_METERING_URL`.
- Always use `make` targets for building and Docker image operations — never construct raw `go build` or `docker build` commands from scratch. Use `make build-linux` for the server binary and `REGISTRY=<ecr> COMMIT=<tag> make docker` for images.

## Git workflow

- Do not commit directly to `main`.
- Before committing, create or switch to a feature branch.
- Changes must reach `main` by opening a pull request and merging that PR.

## Versioning

- `meta.json` at the repository root is the source of truth for the mem9 version.
- Versions start at `1.0.0` and use `MAJOR.MINOR.PATCH`.
- Small fixes and maintenance updates should bump `PATCH`.
- Larger user-facing features should bump `MINOR`.
- Breaking changes or product-level compatibility resets should bump `MAJOR`.
- Release-specific version bumps are a developer decision; do not bump `meta.json` unless the task explicitly asks for a release/version update.
- Every feature entry in `site/` release notes should carry a version tag. Legacy release note entries default to `v1.0.0`; new entries should set the version that corresponds to the feature release.

## Go style

- Format with `gofmt` only.
- Imports use three groups: stdlib, external, internal.
- Use `PascalCase` for exported names, `camelCase` for unexported names.
- Acronyms stay all-caps inside identifiers: `tenantID`, `agentID`.
- Sentinel errors live in `server/internal/domain/errors.go`; compare with `errors.Is()`.
- Wrap errors with `fmt.Errorf("context: %w", err)`.
- Validation errors use `&domain.ValidationError{Field: ..., Message: ...}`.
- HTTP/domain error mapping stays centralized in `server/internal/handler/handler.go`.

## TypeScript style

- ESM only: `"type": "module"`, `module: "NodeNext"` or local package equivalent.
- Always use `.js` on local imports when the package uses NodeNext.
- Use `import type` for type-only imports.
- Formatting is consistent: double quotes, semicolons, trailing commas in multi-line literals.
- Public methods use explicit return types.
- Nullable is `T | null`; optional is `field?: T`.
- No `any`.
- Tool/error strings use `err instanceof Error ? err.message : String(err)`.

## Bash and hooks

- Hook scripts start with `set -euo pipefail`.
- Use Python for JSON/url-encoding helpers instead of `jq` in hook logic.
- `curl` calls use explicit timeouts.

## SQL / storage rules

- Tags are JSON arrays; store `[]`, never `NULL`.
- Filter tags with `JSON_CONTAINS`.
- Every vector search must include `embedding IS NOT NULL`.
- `VEC_COSINE_DISTANCE(...)` must match in `SELECT` and `ORDER BY` byte-for-byte.
- When `autoModel != ""`, do not write the `embedding` column; it is generated.
- `MNEMO_EMBED_AUTO_MODEL` and `MNEMO_EMBED_API_KEY` represent different embedding modes.

## Where to look

| Task                 | File                                        |
| -------------------- | ------------------------------------------- |
| Add/change route     | `server/internal/handler/handler.go`        |
| Memory CRUD / search | `server/internal/service/memory.go`         |
| Confidence recall    | `server/internal/handler/recall.go`         |
| Space Chain routing  | `server/internal/handler/chain_runtime.go`  |
| Webhook dispatch     | `server/internal/handler/webhook.go`, `server/internal/handler/webhook_events.go` |
| Ingest pipeline      | `server/internal/service/ingest.go`         |
| Session storage      | `server/internal/service/session.go`        |
| Source turn decoration | `server/internal/service/search_source_turns.go` |
| Temporal facts       | `server/internal/service/temporal_fact.go`  |
| Activity tracking    | `server/internal/service/activity.go`       |
| TiDB SQL             | `server/internal/repository/tidb/memory.go` |
| Tenant provisioning  | `server/internal/service/tenant.go`         |
| Runtime usage quota  | `server/internal/runtimeusage/`             |
| Metering writer      | `server/internal/metering/`                 |
| CLI command wiring   | `cli/main.go`                               |
| Dashboard frontend   | `dashboard/app/`                            |
| Dashboard backend (sibling repo) | `../mem9-node/apps/api/`        |
| Dashboard worker (sibling repo) | `../mem9-node/apps/worker/`      |
| Claude hooks         | `claude-plugin/hooks/`                      |
| Codex hooks and skills | `codex-plugin/`                          |
| DeepSeek Harness wiring | `dsh-plugin/src/index.ts`          |
| Architecture notes   | `docs/design/`                              |
| OpenCode wiring      | `opencode-plugin/src/index.ts`              |
| OpenClaw wiring      | `openclaw-plugin/index.ts`                  |
| Site copy/content    | `site/src/content/site.ts`                  |
| Production SKILL.md  | `site/public/SKILL.md`                      |

## site/ — Netlify deployment

`/site/` is the deployment directory for the mem9.ai static website.
It is hosted on Netlify and **automatically deployed from the `main` branch**.

| File | Purpose |
|---|---|
| `site/public/SKILL.md` | **Production** SKILL.md — served at `https://mem9.ai/SKILL.md` |

When updating the SKILL.md that agents fetch, edit **only** these two files:

- `site/public/SKILL.md` — production, changes go live within seconds after merging to `main`

Do **not** edit any other copy (e.g. `clawhub-skill/mem9/SKILL.md` has been removed).
Do **not** manually sync to clawhub — Netlify handles publishing automatically.

## Hierarchical AGENTS.md files

Use the local file when you work in these areas:

- `server/AGENTS.md`
- `server/internal/handler/AGENTS.md`
- `server/internal/metering/AGENTS.md`
- `server/internal/service/AGENTS.md`
- `server/internal/repository/tidb/AGENTS.md`
- `server/internal/tenant/AGENTS.md`
- `cli/AGENTS.md`
- `openclaw-plugin/AGENTS.md`
- `opencode-plugin/AGENTS.md`
- `claude-plugin/AGENTS.md`
- `codex-plugin/AGENTS.md`
- `.kimi-plugin/AGENTS.md`
- `site/AGENTS.md`
- `dashboard/app/AGENTS.md`
- `e2e/AGENTS.md`
- `benchmark/MR-NIAH/AGENTS.md`

Validate this map after editing:

```bash
python3 -c 'from pathlib import Path; import re, subprocess; text = Path("AGENTS.md").read_text(); paths = re.findall(r"`([^`]+/AGENTS\.md)`", text); tracked = set(subprocess.check_output(["git", "ls-files", "*AGENTS.md"], text=True).splitlines()); missing = [p for p in paths if p not in tracked]; print("\n".join(missing)); raise SystemExit(1 if missing else 0)'
```

## GitHub access

Prefer `gh` CLI to read GitHub content (issues, PRs, file contents, comments). Fall back
to `curl` or `webfetch` only when `gh` is unavailable or does not work. Examples:

```bash
# View a PR
gh pr view <number>

# Read a file from a specific ref
gh api repos/{owner}/{repo}/contents/{path}?ref={branch} --jq '.content' | base64 -d

# List issues or PR comments
gh issue view <number> --comments
gh pr view <number> --comments
```

### Review loop approval policy

When the user names a specific PR and says `run the review loop`, `use the loop
to resolve review comments`, or equivalent wording, treat that as approval for a
bounded review-comment resolution loop on that PR.

This approval covers only actions required by the loop:

1. Commit changes that directly address review feedback.
2. Push those commits to the PR branch.
3. Post GitHub review-thread replies.
4. Resolve fixed GitHub review threads.
5. Post the configured GitHub reviewer trigger comment, such as `@codex review`.
6. Repeat the same sequence until the loop reaches its configured stop condition.

This approval does not cover force-pushes, rebases, merges, creating new PRs,
deployments, deleting files outside the working tree, or unrelated code changes.
Stop and ask before those actions. Stop and ask if a review comment requires a
product or architecture decision that is not clearly implied by the PR.

## Explicitly absent

- No `.cursor/rules/`, `.cursorrules`, or `.github/copilot-instructions.md` were found.
- No repo-wide TypeScript test runner is configured; plugin tests are package-local.
- No repo-wide TypeScript lint config exists, and the plugin packages do not expose `lint` scripts.
