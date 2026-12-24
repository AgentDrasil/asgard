# Asgard - AI Coding Orchestrator

An AI-powered coding assistant that runs inside Docker and orchestrates CLI-based coding agents (such as antigravity-cli) to handle programming tasks.

## Overview

Asgard is designed to be a self-hosted AI coding solution that:
- Runs entirely in Docker for easy deployment and isolation
- Executes code generation/editing tasks using CLI-based AI agents like `antigravity-cli`
- Provides a simple, accessible way to get AI coding assistance

## Architecture

Asgard is split into a **backend** and one or more **runners**. There is no scheduler: a chat is pinned to one runner and every run of that chat executes there.

- **Backend** (`asgard`, Go): orchestration, the database (SQLite or PostgreSQL, metadata only), agent definitions (read from etcd), the WebUI and the REST/SSE API. It never executes agents, shell commands, git or ttyd itself for a runner-bound chat.
- **Runner** (`asgard-runner`): runs the CLI agents in the bubblewrap sandbox, and owns everything on disk for its chats: the per-chat tmp/session directories, transcripts (`messages.jsonl`), workflow run files, git operations, ttyd terminals, workflow command nodes and the CLI quota queries.
- **AI engine**: CLI-based coding agents (antigravity-cli/claude/opencode/...), installed on the runner.

```
 WebUI / API clients
        |
     Backend  ---- etcd (config, agent definitions)
        ^  mTLS TCP :9311 (runner dials in), yamux session
        |    runner -> backend: NodeControl (run control + events), AgentCallback
        |    backend -> runner: RunnerService (files, git, ttyd, command, cleanup, quota)
     Runner(s) -> bwrap agent sandbox + command sandbox
```

- **Connection**: the runner dials the backend's registry port (`runner.registry_port`, default `9311`) over mutual TLS. The client certificate CN is the runner's node id and must be listed in `runner.allowed_nodes`. One yamux session carries two gRPC directions: runner to backend (`NodeControl` bidi stream for run dispatch/events/acks, `AgentCallback` for sandbox callbacks) and backend to runner (`RunnerService`).
- **Mid-run injection**: `Hub.Inject` sends an `InjectMessage` (run id, unique inject id, prompt, absolute deadline = now + 5s) on the same ordered stream; the runner dials the run's `<sockDir>/inject.sock` (see [agentwrapper/README.md](agentwrapper/README.md)) and answers with an `InjectResult` (`ok`, or `not_injectable` / `error`). It is a best-effort fast path: unless the runner confirms, the backend queues the message normally. Unlike other downstream messages it must never take effect late, so the runner drops an `InjectMessage` whose deadline has passed (also a replay after a reconnect) and answers a repeated inject id from a bounded cache without injecting again; the backend waits until the deadline plus a 1s margin for the result, assuming backend and runner clocks agree within that margin.
- **No message queue**: run events are cached on the runner and replayed to the backend on reconnect (sequence numbers and acks make delivery idempotent). While a runner is offline, messages for its chats stay queued and resume when it reconnects.
- **Chat pinning**: a chat is bound to one runner when it is created (the user picks it in the WebUI sidebar runner dropdown) and the binding is immutable. `call-peer` can only reach agents on the same runner; it may also target an agent in the caller's own chat, with cycle detection and a maximum call chain depth of 4.
- **Config**: runner and agent configuration live in etcd (`ETCD_ENDPOINTS`, `ETCD_PREFIX`, default prefix `/asgard/configs`); both backend and runner need etcd access. The backend's HTTP port is the exception: set `ASGARD_PORT` (default 8080). The `port:` setting is no longer read from etcd: **when upgrading an existing deployment, add `ASGARD_PORT=<your old port>` to the backend service in compose.yaml** (otherwise it listens on 8080 while the published port still points at the old one); the backend logs a warning when it still finds `port:` in etcd. You can then delete `port:` from etcd so that, if the etcd configuration cannot be loaded, the backend stays up on the right port and `/api/system/status` reports the reason instead of the process restarting.

## Filesystem Layout

All Asgard-owned paths are rooted at `~/asgard` and are **not configurable**
(single source of truth: [`pkg/paths`](pkg/paths/paths.go)):

```
/asgard/                    # Shared root (backend & runner)
├── config/                 # config.yaml, keys.yaml, ca/{ca.crt,ca.key}
├── agents/                 # agent definitions
├── teams.yaml              # agent team definitions
├── agents-cache/           # agent definitions materialized from etcd
├── logs/                   # backend service logs
└── data/                   # backend only
    ├── avatars/            # cached OIDC user avatars (served locally)
    └── data.db             # SQLite database (+ -wal/-shm)

/session-data/              # Runner: cross-session scratch & persistent storage
├── sessions/<chatID>/      # persistent per-session data  → sandbox /session
├── tmp/<chatID>/           # per-session scratch data      → sandbox /tmp
└── logs/                   # runner and sandbox tool logs

/certs/                     # Runner TLS: tls.crt, tls.key, ca.crt (fixed, read-only)
/accounts/                  # Runner: local CLI accounts (agy, claude)
├── agy/<alias>/            # 0700, contains antigravity-oauth-token (0600)
└── claude/<alias>/         # 0700, Claude config directory (CLAUDE_CONFIG_DIR)
/home/user/                 # Runner: persistent home directory (0700, agy brain/session files, tool caches, ~/.gemini, ~/.claude)

/data/                      # Workspaces, mounted by docker compose (run_dirs / mount_dirs)
```

The layout above exists on every machine that runs an Asgard process. On the **backend** only `config/`, `logs/`, the database, `avatars/` and the materialized agent cache (`data/agents-cache`, built from etcd) are used; `/session-data/sessions`, `/session-data/tmp` (the chat directories), `/home/user`, and `/accounts` live on the **runner** that owns the chat.

The SQLite database path is fixed (`dsn` is only used for `db: pg`). `aw`'s own
`~/.config/aw/config.yaml` and the web UI static asset path (`webui_path`) are
not part of this layout.

## Runner Accounts

CLI provider accounts (for `agy` and `claude`) are managed on runner instances and stored on the runner's local disk under `/accounts` (customizable via `ASGARD_ACCOUNTS_DIR`, mounted from `./runners/<runner>/accounts`).

### Layout

- **`agy`**: `/accounts/agy/<alias>/antigravity-oauth-token` (file `0600`, directory `0700`).
- **`claude`**: `/accounts/claude/<alias>/` (directory `0700` containing `.credentials.json` and session state, used as `CLAUDE_CONFIG_DIR`).
- **Alias validation**: Aliases must match `^[a-z0-9][a-z0-9_-]{0,31}$`. Path traversal is strictly rejected.

### Commands

Run commands inside the runner container:

```bash
# agy: login, list, remove
docker exec -it asgard-<runner> aw agy login <alias> [--force]
docker exec -it asgard-<runner> aw agy list
docker exec -it asgard-<runner> aw agy remove <alias>

# claude: login, list, remove
docker exec -it asgard-<runner> aw claude login <alias> [--force]
docker exec -it asgard-<runner> aw claude list
docker exec -it asgard-<runner> aw claude remove <alias>
```

- `login <alias>`: Launches an interactive login session with stdio attached. On success, securely saves credentials under the alias with strict file/directory permissions. Overwriting an existing alias requires `--force`.
- `list`: Prints configured account aliases one per line.
- `remove <alias>`: Deletes the alias account directory.

### Migration from etcd-distributed credentials

Previously the etcd keys `credentials/agy/antigravity-oauth-token` and `credentials/claude/.credentials.json` were synced to every runner's `~/.gemini` / `~/.claude`. They are now ignored: runners no longer read or write them. Log in on each runner instead (`docker exec -it asgard-<runner> aw agy login <alias>` and `... aw claude login <alias>`). Stale keys can be removed from etcd with the existing `cfgctl push --prune` flow (delete the files from `etcd-tree/credentials/agy` and `etcd-tree/credentials/claude`, then `just publish`). Startup validation passes when at least one account holds credentials, falling back to a manually provisioned host `~/.gemini` / `~/.claude`.

### Why Local Disk Instead of etcd?

Runner accounts live on local disk rather than in etcd for several reasons:
- **Security & Scope**: OAuth refresh tokens and CLI configuration directories belong strictly to the runner that executes the chats. Distributing them via etcd would unnecessarily expose credential material across all nodes.
- **Stateful CLI Configs**: Claude requires a complete configuration directory (`CLAUDE_CONFIG_DIR`) with local state and caches, which is ill-suited for storage in etcd key-value pairs.
- **Isolation & Concurrency**: Storing credentials locally avoids etcd write contention, key-value size limits, and synchronization races while ensuring strict filesystem permissions (`0700`/`0600`) backed by a dedicated runner-local volume mount (`./runners/<runner>/accounts:/accounts`).

Claude sandboxes bind the selected account directory (read-write) as `~/.claude`, so each account keeps its own credentials, config and projects. When a run resumes a session (`--session`) that lives in a different account than the one chosen, the runner relays only that session's file family (`projects/*/<sid>.jsonl` and `<sid>/`, `file-history/<sid>`, `session-env/<sid>`, `todos/<sid>-*.json`) into the chosen account before the sandbox starts. Credentials, `.claude.json` and `sessions/` are never copied: claude refresh tokens rotate, so exactly one account directory must own each credential. Concurrent sandboxes on the same account share its directory.

**Account selection** is per `(cli, model)`: an agent run uses the first account (sorted alias order) that still has quota for its model, so account A can serve `gemini-3` until its quota is exhausted while a concurrent run needing `gemini-4` (which A has no quota for) uses account B. Rules:
- `ASGARD_<CLI>_ACCOUNT` (e.g. `ASGARD_AGY_ACCOUNT`) always wins when set.
- With zero or one account no quota lookup happens.
- Otherwise each account's quota is read (cached per `(cli, alias)` for 60s, one shared fetch for concurrent runs). A model with no quota entry on an account counts as available; an entry is exhausted when its remaining fraction or any of its limits is `0`. If every account is exhausted, the account whose quota refreshes first is used.
- If an account's quota cannot be fetched it is treated as available (a warning is logged), so selection falls back to the first alias.

**Quota policy** decides per account when a quota is "too low to use", instead of one fixed 10% for everything. Profiles are shared plan templates in the aw config (`aw/config.yaml` in the etcd tree); each account is bound to one, so several accounts of the same plan share a profile:

```yaml
quota_profiles:
  "claude-20":                    # a claude $20 plan: stop at 10% of the 5h window or 5% of the weekly one
    thresholds: { "5h": 0.10, "weekly": 0.05 }
  "agy-50":                       # an agy plan that only has a weekly window
    thresholds: { "weekly": 0.08 }
  "ppr":
    unlimited: true
  "default":                      # accounts without a binding
    thresholds: { "*": 0.10 }
```

- Thresholds are per quota window (limit name, exact or a glob such as `weekly*`, the most specific matching glob winning; `*` is the fallback) and apply independently: an account is unusable as soon as any window is at or below its own threshold. Without per-window limits the headline remaining fraction is checked against `*`. `unlimited: true` marks a pay-per-request profile.
- Profiles are free-form: name them per CLI and plan size (`claude-20`, `agy-50`, ...) and list only the windows the plan has. A window is a limit name exactly as `aw usage --cli <cli>` reports it in `limits[].name` (claude: `5h`, `weekly`, `weekly:<model>`; agy: `5h`, `weekly`; zai's 5-hour token limit, via opencode and simplest, is also `5h`, while its tool-call quota keeps the name `TIME_LIMIT`; other providers name their own), matched case-insensitively; windows the plan lacks are ignored, so a weekly-only plan just omits `5h`. Quote keys that are not plain words (`"*"`, `"weekly:sonnet only"`).
- `asgard-init` generates them: `--quota-profile claude-20:5h=0.10,weekly=0.05 --quota-profile agy-50:weekly=0.08 --quota-profile ppr:unlimited` (repeatable; `<name>:<window>=<ratio>,...` or `<name>:unlimited`, keys are quoted for you) writes them into `etcd-tree/aw/config.yaml`. On an existing deployment, run `asgard-init --quota-profiles` without a value (interactive): it asks for each profile and window thresholds and adds them to the config, leaving everything else, including profiles you already defined, as it is; then `just publish`. It never defines `default`, so without profiles nothing changes.
- Bind an account on the runner with `aw <cli> login <alias> --profile <name>` or `aw <cli> profile <alias> [name|--clear]` (`agy` and `claude`). The binding is the file `.asgard-profile` in the account directory; re-login keeps it. Unbound accounts use the `default` profile.
- The host passes the selected account's profile into the query sandbox as `ASGARD_<CLI>_PROFILE`; `aw usage` evaluates it and attaches `usable` and `reason` to each model entry. Account selection and the automatic target selection of an agent run use that verdict. Without any `quota_profiles` no verdict is attached and the previous behavior (10% for automatic selection, exhausted at `0` for accounts) stays.
- With two or more accounts of a CLI, the automatic target selection of a run looks at every account (cached per account for 60s) and counts the target as available when any account can serve it, so one low account no longer rules the whole CLI out; `chooseAccount` then picks that account. Accounts are queried concurrently and the check is bounded by 20s; like `chooseAccount`, an account that has no entry for the model counts as available.
- An explicitly selected model is refused when it has no quota at all or its account's quota policy rejects it, and the quota prompt then does not offer to force it. (A target whose profile is `unlimited` but whose CLI reports 0 remaining is still offered no "Use" button, though forcing it would be accepted; no current provider does that.)

`/api/quota` reports quota per account for `agy` and `claude`: each runner queries every account separately (in a sandbox pinned to that account) and the usage entries carry an `"account": "<alias>"` field (omitted for CLIs without accounts). An account whose query fails (or has no credentials) yields a status-only entry instead: no `model`, `"status"` of `no_credentials` or `error`, and the error text in `"message"`; a CLI with no accounts and no login reports the same. The UI shows these as notices.

## Sandbox Architecture

To prevent untrusted code generated or executed by the AI agents from compromising the system or stealing sensitive authentication tokens (e.g., credentials stored in `~/.gemini`), Asgard employs a dual-sandbox architecture based on [bubblewrap (bwrap)](https://github.com/containers/bubblewrap).

The sandboxes are started by the **runner** (the backend only dispatches runs to it); the bwrap argument construction lives in [agent.go](pkg/bwrap/agent.go), [cmdexec.go](pkg/bwrap/cmdexec.go), and [mounts.go](pkg/bwrap/mounts.go) (alongside [bwrap.go](pkg/bwrap/bwrap.go) for base args). Sandbox callbacks (ask-user, call-peer, find-peer, subagent, show-output, asgard-merge, status, metrics) go agent sandbox → runner (`/fakebash/asgard.sock`) → backend over the runner connection.

```mermaid
graph TD
    subgraph Host Process [Runner]
        RunGo[run.Go]
        SockDir[Host Socket Directory]
    end

    Backend[Backend]
    RunGo <-->|mTLS + yamux gRPC| Backend

    subgraph AgentSandbox [Agent Sandbox (bwrap)]
        AW[aw/agent wrapper]
        FakeBashClient[fakebash client]
        AW -->|Runs Shell Cmd| FakeBashClient
    end

    subgraph CmdSandbox [Command Execution Sandbox (bwrap)]
        FakeBashDaemon[fakebashd daemon]
        Shell[bash shell in PTY]
        FakeBashDaemon -->|Spawns / Manages| Shell
    end

    RunGo -->|Spawns| AgentSandbox
    RunGo -->|Spawns| CmdSandbox
    SockDir ---|Mounts to /fakebash| AgentSandbox
    SockDir ---|Mounts to /fakebash| CmdSandbox
    FakeBashClient <-->|gRPC over /fakebash/fakebash.sock| FakeBashDaemon
    AW <-->|asgard.sock callbacks| RunGo
```

### Personal API keys (credential proxy)

Users add their own API keys in the WebUI (Settings → proxy secrets), each with the **host**, optional **path prefix** and **header** the key is used with. There is no server-side proxy configuration: the runner always runs a credential proxy on an ephemeral loopback port.

For every run the runner gives the sandbox a random per-run dummy value under the key's env name (usable as `/env:NAME` in the chat box) and registers the real key with the proxy. When a request to the key's host (and path prefix) carries the dummy in the key's header, the proxy swaps in the real key, so the real value never enters a sandbox. The key's host is only decrypted (MITM) while a run that uses it is active. Keys without a host are not exposed.

**`simplest` setup.** The `simplest` CLI reads its provider key from `key.yaml` (`$SIMPLEST_KEY_PATH`, `$SIMPLEST_CONFIG_PATH`, `~/.config/simplest/key.yaml`, `~/.simplest/key.yaml`) or, without a file, from `GEMINI_API_KEY` / `OPENAI_API_KEY` in its environment. Inside a sandbox that environment value exists only as a personal API key (the proxy-masked dummy above); the runner's own Gemini key is never passed in.

### 1. The Dual-Sandbox Concept

When executing an agent, Asgard starts two parallel sandboxes using Bubblewrap:

**Sandbox environment.** Both sandboxes start from an empty environment (`bwrap --clearenv`); the runner's own environment (`ETCD_*`, `ASGARD_RUNNER_*`, API/KMS keys, ...) is no longer inherited. A sandbox sees only `HOME`, `PATH` and `TZ`, an allowlist of host variables (user name, locale and terminal, `XDG_*` base directories, the fakebash timeout tunables, Asgard's own path overrides `AW_CONFIG`, `OPENCODE_AW_CONFIG` and `SIMPLEST_*_PATH`, and the operator's upstream proxy / CA variables), the per-run `ASGARD_*` variables the runner sets on purpose, and the proxy variables. Toolchain variables that are not on the allowlist (`GOPROXY`, `RUSTUP_HOME`, `JAVA_HOME`, `PIP_INDEX_URL`, ...) can be let in by the runner's operator with `-sandbox-env-passthrough` / `ASGARD_RUNNER_SANDBOX_ENV_PASSTHROUGH`; the list comes only from the runner's own configuration, never from a request, and runner-only/secret names (`ETCD_*`, `ASGARD_RUNNER_*`, API keys, KMS settings) and the variables the sandbox enforces (`HOME`, `PATH`, proxy/CA) are refused even if listed. The values are handed to `bwrap` through `--args FD` (an in-memory file), not on its command line, so `ASGARD_RUN_TOKEN` and proxy URLs are not visible in `/proc/<pid>/cmdline` to other users of the runner host.

Both sandboxes bind-mount per-chat directories of the runner host: `/session-data/tmp/<chat-id>` at `/tmp` and `/session-data/sessions/<chat-id>` at `/session` (persistent per-chat scratch space, cleaned up together with the session).
The `/session` mount stores the per-session message transcript stream (`messages.jsonl`) and workflow execution run outputs and node logs (`workflows/<runID>/`). Each sandbox instance is strictly isolated to its own single session directory (`/session-data/sessions/<chat-id>`), preventing cross-session data leakage while allowing the agent compliant visibility into its own conversational transcript and intermediate workflow artifacts.

*   **Agent Sandbox**: Runs the agent wrapper process (`aw`).
    *   This sandbox has access to the agent's authentication credentials (e.g., `~/.gemini`, `~/.claude` or `~/.config/opencode`) so it can make API calls to LLM providers.
    *   System directories (`/bin`, `/usr/bin`, etc.) are mounted read-only.
    *   `/bin/bash` and `/usr/bin/bash` are bind-mounted to [fakebash](fakebash/cmd/fakebash/main.go) to intercept any shell command executions by the agent.
*   **Command Execution Sandbox**: Runs the [fakebashd](fakebash/cmd/fakebashd/main.go) daemon.
    *   This is where actual shell commands requested by the agent are executed.
    *   It mounts the active `runDir` read-write, allowing commands to read/write workspace files.
    *   **Credential Masking**: To prevent credential theft, sensitive directories such as `~/.gemini`, `~/.claude` and `~/.local/share/opencode` are masked with empty `tmpfs` mounts, ensuring that commands executed by the agent cannot read authentication keys.

### 2. Communication Protocol (`fakebash` & `fakebashd`)

The host process initializes a temporary host directory and bind-mounts it to `/fakebash` inside both sandboxes.

1.  **Command Interception**: When the agent attempts to run a shell command, it calls `/bin/bash`, invoking the `fakebash` client.
2.  **Allowlist Filtering**: The `fakebash` client checks if the command is in the allowlist (e.g., `agystatusline`, `show-output`). If allowlisted, it runs directly in the Agent Sandbox.
3.  **gRPC Forwarding**: Otherwise, `fakebash` establishes a gRPC connection over the Unix socket file at `/fakebash/fakebash.sock` to the `fakebashd` daemon running in the Command Execution Sandbox.
4.  **Execution & Streaming Persistence**: `fakebashd` executes the command and streams stdout/stderr chunks and exit codes back to `fakebash`. `fakebash` streams output directly to disk under `/tmp/fakebash-outputs/c-<unix-ms>-<pid>-<rand>.log` (atomic symlink at `latest.log`) with $O(1)$ memory usage.
5.  **Adaptive Compression & Escape Hatch (`show-output`)**:
    - **Fast-path Short Circuit**: Commands with output $< 256$ bytes and $\le 5$ lines immediately pass through untouched without evaluation latency.
    - **Level 1 Classifier**: Quick classification using TypeSafe Jev System One (`keep_raw`, `drop_on_success`, `extract_failure`, `summarize`).
    - **Level 2 Summarizer (10KB Threshold)**: Failed or verbose outputs $< 10$KB are summarized by Gemini Flash Lite directly; outputs $\ge 10$KB trigger the Inspector heuristic range extraction mode to prevent token overflow.
    - **Control Flags**:
      - Set `ASGARD_BASH_COMPACT=0` or `ASGARD_BASH_COMPACT_RAW=1` to completely disable output compression and pass raw output directly.
      - Configure `ASGARD_BASH_WATCHDOG_TIMEOUT` (default: 30s) for long-running command auto-passthrough.
      - Configure `ASGARD_GEMINI_TIMEOUT_MS` and `ASGARD_JEV_TIMEOUT_MS` for evaluation timeouts.
    - **Keys stay on the runner**: `TYPESAFE_API_KEY` and `GEMINI_API_KEY` (and the compass model) never enter a sandbox. The sandboxed `fakebash` sends only the command, its exit code and an output sample over the per-run `/fakebash/asgard.sock` (`POST /compass/classify`, `POST /compass/summarize`); the runner, which owns the keys (config or its own environment), makes the Jev / Gemini call and returns the strategy or summary with its token usage. The question and prompts are fixed on the runner, so a sandbox cannot use the route as a general LLM proxy. Each request body is capped at about 1 MiB, a run may have 4 calls in flight and 120 per minute (429 beyond that), and a call is cut off after 30s. If the runner has no key, the call fails, or the sandbox has no socket (e.g. workflow command nodes), `fakebash` falls back to the raw output.
    - **show-output CLI**: The agent or developer can view raw, uncompressed outputs at any time via `show-output`:
      ```bash
      show-output              # Inspect output of latest executed command
      show-output <cmd-id>     # Inspect output of a specific command ID
      show-output --tail=50    # View the last 50 lines
      show-output --grep=FAIL  # Filter lines matching regular expression
      show-output --path       # Print absolute path to the raw log file
      ```
      *(Note: `show-output` shares the output directory `/tmp/fakebash-outputs`, filename convention `c-<unix-ms>-<pid>-<rand>.log`, and symlink `latest.log` with `fakebash/storage.go` as a standalone utility with no shared internal package dependencies.)*


## Deploying the Backend and Runners

### Backend configuration

Add a `runner` section to `~/asgard/config/config.yaml` (or the etcd config tree). Without it the runner listener is disabled and the backend cannot run any agent (every chat message fails with "no runner configured"); the WebUI, configuration and metadata APIs still work.

```yaml
runner:
  tls_cert_file: /certs/server.crt   # backend server certificate (required)
  tls_key_file: /certs/server.key    # required
  client_ca_file: /certs/ca.crt      # CA that signed the runner certificates (required)
  registry_port: 9311                # default 9311
  allowed_nodes: [runner-1]          # runner ids (client certificate CNs) allowed to connect
```

An empty `allowed_nodes` is valid and lets no runner connect. The section can be changed through live config reload.

**Agent definitions live in etcd** (`ETCD_ENDPOINTS` is required; `ETCD_PREFIX` defaults to `/asgard/configs`), not in `~/asgard/agents`:

```
<prefix>/agents/teams.yaml                      # teams (global)
<prefix>/agents/<agent_id>/<files>              # global agent: config.yaml, AGENTS.md, workflow.yaml, ...
<prefix>/runners/<node_id>/agents/<agent_id>/…  # agent that only exists on that runner
```

A runner's effective agent list is the global agents plus its own. Defining the same id both globally and under a runner is an error that invalidates that runner's list (the global list is unaffected). A parse error in a global agent or `teams.yaml` is fatal for loading; one under `runners/<node_id>/` only affects that runner.

API additions:
- `GET /api/runners`: `{"backend_version": "...", "runners": [{"node_id", "online", "last_seen", "version", "active_runs", "supported_clis": {cli: [models]}}]}`.
- `GET /api/quota[?runner=<node_id>]`: the quota lives on the runners. With `?runner=` it returns that runner's flat `{"<cli>": [ModelUsage...]}` (404 unknown, 503 offline, 502 runner error). Without it, one online runner returns the same flat object; otherwise `{"runners": {node_id: {...}}, "errors": {node_id: "..."}}` (503 when none is online).
- `POST /api/sessions` and the first `POST /api/agents/{id}/message` of a chat require `runnerId` (when runners are configured).
- Scheduled (cron) workflows of a global agent must set `runner_id` in the workflow definition; runner-owned agents always run on their own runner.

### Runner access (admin assignment)

A runner is **not assigned to any user** when it first connects: nobody can start a chat on it until an administrator assigns it. Assignments live in the `runner_assignments` table (`node_id`, `user_subject`, `assigned_by`, `created_at`); the `users` table lists the users an admin can pick (a user appears after their first login).

- An administrator is a user whose OIDC role claim contains `admin` (the same role that guards `/api/manage/*`). The role alone grants no runner; an admin must assign runners to themselves too.
- `GET /api/runners` only returns the runners assigned to the caller. Starting a new chat (`POST /api/sessions`, first `POST /api/agents/{id}/message`) on a runner that is not assigned to the caller returns `403`. The same check applies to messages and queue operations on an already-bound chat, so revoking a user's assignment cuts them off from that runner's chats too (running work is not interrupted). `call-peer` stays on the caller's runner. Chats have no owner: any user assigned to a runner can use that runner's chats.
- `GET /api/manage/runners` (admin): `{"runners": [{"node_id", "online", "users": [subject]}], "users": [{"subject", "name", "email"}]}`.
- `PUT /api/manage/runners/{node}/users` (admin) with `{"users": [subject, ...]}` replaces the users assigned to that runner. Changes are logged with the acting admin.
- The WebUI shows a "Runner Access" panel in Settings to admins.

### Runner certificates

The runner authenticates with a client certificate whose **CN is its node id**; the backend verifies it against `runner.client_ca_file` and checks the CN against `runner.allowed_nodes`. Example with a private CA (adjust names; the backend certificate must carry a SAN matching the host runners dial, or set the runner's `-server-name`):

```bash
openssl req -x509 -newkey rsa:4096 -nodes -days 3650 -subj "/CN=asgard-ca" -keyout ca.key -out ca.crt

# backend (server) certificate
openssl req -newkey rsa:4096 -nodes -subj "/CN=backend" -keyout server.key -out server.csr
printf 'subjectAltName=DNS:backend\nextendedKeyUsage=serverAuth\n' > server.ext
openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 825 -extfile server.ext -out server.crt

# runner (client) certificate: CN = node id
openssl req -newkey rsa:4096 -nodes -subj "/CN=runner-1" -keyout runner-1.key -out runner-1.csr
printf 'extendedKeyUsage=clientAuth\n' > client.ext
openssl x509 -req -in runner-1.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 825 -extfile client.ext -out runner-1.crt
```

TLS 1.3 is required. The runner re-reads its certificate files on every reconnect, so rotation needs no restart. Node ids are also used as path segments in etcd, so they must be simple ids (no `/` or `..`).

### Running a runner

`asgard-runner` takes flags, with environment variables as fallback:

| Flag | Environment | Meaning |
|---|---|---|
| `-backend` | `ASGARD_RUNNER_BACKEND` | backend registry address `host:port` (required) |
| `-server-name` | `ASGARD_RUNNER_SERVER_NAME` | name checked in the backend certificate (default: host of `-backend`) |
| `-allow-unsandboxed-commands` | `ASGARD_RUNNER_ALLOW_UNSANDBOXED_COMMANDS` | **insecure, development only**: lets workflow command nodes with `sandbox: false` run without bubblewrap |
| `-sandbox-env-passthrough` | `ASGARD_RUNNER_SANDBOX_ENV_PASSTHROUGH` | comma-separated host variable names (e.g. `GOPROXY,RUSTUP_HOME,JAVA_HOME,PIP_INDEX_URL`) copied into the sandboxes; see the "Sandbox environment" section above |

The runner reads TLS certificates from fixed paths inside `/certs`:
- Client certificate: `/certs/tls.crt` (CN is runner node id)
- Client key: `/certs/tls.key`
- CA certificate: `/certs/ca.crt`

The runner also needs the same `ETCD_ENDPOINTS` / `ETCD_PREFIX` as the backend (agent definitions and credential config), and the agent CLIs of the user it runs as, with agy/claude logged in via `aw <cli> login <alias>` (see Runner Accounts). Workflow command nodes run in the bubblewrap sandbox by default and fail closed: if the runner's sandbox setup is not ready the node fails; `sandbox: false` is refused unless the operator enabled the flag above (a request can never enable it).

Constraints to know before deploying:
- **Runner root directories must be real paths.** The directories agents and workflows may use (their `run_dirs` and mount dirs) and the runner's data roots are opened without following symlinks. A root that is, or lies under, a symlink is refused (fail closed); mount or configure the resolved path instead.
- **Keep the runner's TLS key out of the sandbox.** The command sandbox bind-mounts the runner user's `$HOME` read-write and only masks specific paths (`~/asgard/config`, `~/asgard/data`, `~/.ssh`, agent credential directories). The runner does **not** verify where its key lives, so a key under `$HOME` (or under any run dir/mount dir) is readable by agents and lets them impersonate the runner. Put the certificate files outside `$HOME` (for example `/certs`, as in the Docker example) with permissions limited to the runner user.
- **Host runner volume ownership.** The runner container runs as a non-root `user` (UID 1000, GID 1000). Host-mounted directories such as `./runners/<runner>/home`, `./runners/<runner>/accounts`, and `./runners/<runner>/session-data` must be writable by UID 1000.
- **bubblewrap needs unprivileged user namespaces.** Inside Docker run the runner with a seccomp profile that permits `clone`/`unshare`/`mount`/`pivot_root` (for example `--security-opt seccomp=unconfined`) and, where AppArmor restricts user namespaces, `--security-opt apparmor=unconfined`. The sandbox mounts a fresh `/proc` in a new pid namespace, which Docker refuses while it masks parts of `/proc`; also pass `--security-opt systempaths=unconfined` (the runner runs as a non-root user with no capabilities).

### Docker images and versions

Two images are built from the `Dockerfile` (CI pushes both): `ghcr.io/agentdrasil/asgard-backend` (orchestration server, WebUI) and `ghcr.io/agentdrasil/asgard-runner` (agent CLIs, bwrap, ttyd, `asgard-runner`). Build locally with `just build-image-backend`, `just build-image-runner` or `just build-image`. Example run of a runner:

```bash
docker run --security-opt seccomp=unconfined \
  -e ETCD_ENDPOINTS=http://etcd:2379 \
  -v ./certs:/certs:ro -v ./runner-asgard:/asgard -v ./session-data:/session-data \
  -v ./runner-home:/home/user \
  ghcr.io/agentdrasil/asgard-runner:main \
  -backend backend:9311
```

See [examples/compose.prod.example.yaml](examples/compose.prod.example.yaml) for a backend plus runner compose file.

Builds derive their version `YYYY-MM-DD-HH-MM-SS:abc123ed` from Go's embedded VCS build info (UTC commit time and short commit), falling back to `dev` when unavailable; Docker tags use `-` instead of `:`. Backend and runner versions are shown in the WebUI under Settings → Runners and returned by `GET /api/runners`; the runner also logs its version at startup (`asgard-runner starting`). Local CLIs (`aw`, `agystatusline`, `agent-validate`, `asgard-init`) support `version` and `--version`.

### Upgrading: `simplest` needs its own key

Sandboxes no longer receive the runner's `GEMINI_API_KEY` / `TYPESAFE_API_KEY` (command-output compression now runs on the runner). `simplest` used to start without a `key.yaml` because that real `GEMINI_API_KEY` doubled as its environment fallback; that no longer works. Give `simplest` either a `key.yaml` (`$SIMPLEST_KEY_PATH`, `~/.config/simplest/key.yaml`) or a personal `GEMINI_API_KEY` / `OPENAI_API_KEY` in the WebUI proxy secrets (the sandbox gets the proxy-masked dummy, see "Personal API keys"). Without one, `agent-validate` and the run fail with a `simplest setup validation failed` error.

### Upgrading a single-machine install

1. Add the `runner` section above and list the runner id in `runner.allowed_nodes`.
2. Generate certificates in `./certs` (`tls.crt`, `tls.key`, `ca.crt`) and start a runner on the same host (or a new one), with the node id from the list. If upgrading from an older layout where chat data lived under `~/asgard/data/{sessions,tmp}` (or `./runner-asgard/data/{sessions,tmp}`), move those directories into the new `/session-data` volume:
   ```bash
   mkdir -p ./session-data
   mv ./runner-asgard/data/sessions ./session-data/sessions
   mv ./runner-asgard/data/tmp ./session-data/tmp
   ```
   The runner owns `/session-data/sessions` and `/session-data/tmp` now.
3. Move the agent definitions and `teams.yaml` into etcd (`agents/…`, see above).
4. At startup the backend binds every existing chat without a runner to the **first** entry of `allowed_nodes` (`BackfillRunnerNodeID`; cron sessions take the runner from the workflow). Put the runner that holds the old chat data first.
5. Scheduled workflows of global agents need `runner_id`.

### Operations notes and known limitations

- **Transcripts live on the runner.** The backend database only holds metadata. While a runner is down its chats' history, files and terminals are unavailable until it reconnects.
- **Cleanup** runs daily on the backend: chats inactive for a month are removed through the runner's `Cleanup` RPC, and the database record is deleted only after the runner confirms. An offline runner is retried the next day.
- **Legacy workflow runs**: `workflow_runs` rows written before the split stored the DAG spec and input in database columns. These are not migrated and are no longer readable; the columns are left untouched.
- Runs lost because a runner restarted are reported as failed and are **not** automatically re-dispatched.
- Finalized run ids are stored in the backend database (`finalized_runs`) and are not pruned.
- Sandbox execution on the runner has so far been validated by unit tests (the generated bwrap arguments); the first real deployment is the actual validation.
- Confined file access resolves paths beneath the root with `openat2`, but bwrap binds directories by path, so a TOCTOU window exists between resolution and bind.
- A `/tmp` absolute path is ambiguous between the sandbox's `/tmp` (the chat's tmp directory) and the runner host's `/tmp`.

## Subagents

An agent can start other agents as **subagents** to do work in parallel (research, review, a self-contained edit) and collect their results. This differs from `call-peer`, which is a synchronous call of one agent into another's chat: a subagent is its own **child chat** (new chat id, same runner as the parent, linked by `parentChatId`) with its own transcript, SSE stream and sandboxes, runs asynchronously, and the parent decides when to look at it. The only interface is the `/bin/subagent` CLI in the sandbox (no MCP); it follows the same path as the other sandbox callbacks (agent sandbox → runner → backend `AgentCallbackService`). The runner stamps the caller's chat and agent identity on every call, so an agent can only act on its own children and their descendants.

### Limits

*   **Team restriction.** `--agent` must be an agent on the caller's current team, the same rule as `call-peer`/`find-peer`. A target agent whose worktree root differs from the spawn tree's is refused. `--model` may override the model per spawn (e.g. a cheaper one).
*   **Nesting.** Subagents may spawn subagents. The depth limit of 4 (the root agent counts as 1) is one counter shared with `call-peer` chains, so mixing the two cannot get around it.
*   **Fan-out.** At most 4 children of one parent run at the same time (a spawn beyond that is refused with a limit error; restarting an idle child with `subagent send` counts toward the same cap, and so does a `subagent ask` that starts a resumed turn of an idle child, see [Asking another chat](#asking-another-chat-subagent-ask--answer)).
*   **`ask-user`.** The agent config field `ask_user` (`allow` | `deny` | `escalate`) sets what the sandbox `ask-user` command does. `allow` asks the user and blocks. `deny` fails at once with an error and no chat message instead of blocking. `escalate` resolves the `user` topic of the caller's [routing table](#routing-table-subagent-route) and behaves like `subagent ask --to <target>` with the question prefixed `(escalated ask-user) `: it blocks for the default ask wait of 90s (below the 120s kill of the usual agent CLIs' command tool; counted against the blocking-call caps) and returns the target's answer as the ask-user reply; without an answer in time it fails with `no answer yet from <target>; qid <qid>; continue with: subagent ask --resume <qid>`. The target may itself ask the user (when it is a root chat that is allowed) before it answers. Defaults when unset: a root chat is `allow`; a subagent chat is `escalate` when its `user` route resolves to another chat (by default the root chat), otherwise `deny`. An `escalate` whose `user` route resolves to the caller itself falls back to `allow` for a root chat and is denied for a subagent. An explicit value always wins. The deny error points at `subagent ask --topic <t>` and `subagent route list`; a denied agent should end its turn with the question as its final output (the parent reads it via `subagent wait`/`status`) or send a non-blocking `subagent reply`. The `QUESTION:` last-line form is only the convention of [examples/subagent-team](examples/subagent-team). `POST /api/ask-user` follows the same decision (403 on deny; an escalation failure is a 200 with `error`), asks as the resolved agent config or the chat's current agent (never a name from the request) and counts against the same global and per-tree blocking caps (429 when exceeded). If the answer reaches nobody because the caller's RPC was gone, a retry of the same call returns `the answer was delivered to you as a message ([answer <qid> ...]); qid <qid>`. An archived target is unavailable (see Routing table), so an escalation to it is denied. Workflow `human` nodes are not affected.

### The `subagent` CLI

```bash
subagent spawn --agent <name> [--model <m>] [--readonly] [--label <l>] -- <prompt>   # prints the child id, returns at once
subagent list                          # direct children: id, label, agent, model, state, last activity
subagent tree                          # the whole spawn tree (root + all descendants): id, parent, agent, label, state, mode, depth; your row is marked *
subagent status <id>                   # state, tail (last ~2000 bytes) of the last output
subagent send <id> -- <text>           # injected into the running turn (claude/agy), else queued / started as a turn
subagent wait [<id>...] [--any|--all] [--timeout 90s]    # block until done, or until a message from another agent arrives; default 90s, capped at 300s server side
subagent kill <id>                     # stop the child and all of its descendants
subagent reply -- <text>               # child only: message the parent mid-run
subagent ask --to <chat-id> [--timeout 90s] -- <question>    # ask any other chat of the spawn tree and block until it answers
subagent ask --topic <t> [--timeout 90s] -- <question>       # like --to, but the chat comes from your routing table
subagent ask --resume <qid> [--timeout 90s]                  # keep waiting for a question you asked earlier
subagent answer <qid> -- <text>        # answer a question addressed to you (once)
subagent questions                     # open questions addressed to you, and your own pending ones
subagent route add --topic <t> --to <chat-id> [--note <text>]   # route a topic to a chat of your tree, on your own chat
subagent route rm --topic <t>          # remove your own entry for the topic
subagent route list                    # your effective routing table
```

`subagent tree` is read-only and may be called by any chat of the spawn tree: the backend derives the tree from the caller's own chat (the runner-stamped identity), finding the root the same way it does for `/shared` and worktrees, so a chat of another tree is never visible. Rows are depth first (root first); the root has parent `-`, no mode and state `running`, `queued` (waiting for the checkout lock; not remapped) or `idle`; depth is 0 for the root. The list is loaded in one recursive query and capped at 1024 chats: when the tree is larger, `truncated: true` (JSON) and a `truncated:` footer line say it is incomplete. A chat's own id is `$ASGARD_CHAT_ID` and its row in `tree` is marked `*` (`self: true` in JSON), which is how agents learn their own id and the ids of their peers. `--json` works on every command; exit codes are 0 (ok), 1 (error), 2 (usage), 3 (still waiting: only `ask`, whose timeout passed without an answer; the question stays open). States are `running`, `queued` (a writable child waiting for the checkout lock), `done`, `failed`, `killed`. `wait` without ids waits for all live (running or queued) children, `--all` is the default, and a child that is still running at the timeout is reported as `still_running`. Outputs come back as a bounded tail (status ~2000 bytes, wait ~1500); the wait result's note points the agent at `/shared` for files the child wrote and at `subagent status <id>` for the tail. The HTTP routes inside the sandbox are `/subagent/{spawn,list,tree,status,kill,send,wait,reply,ask,answer,questions,route/add,route/rm,route/list}` on `/fakebash/asgard.sock`; the backend side is `AgentCallbackService.{SpawnSubagent,ListSubagents,SubagentTree,SubagentStatus,KillSubagent,SendToSubagent,WaitSubagents,ReplyToParent,AskSubagent,AnswerSubagent,SubagentQuestions,AddSubagentRoute,RemoveSubagentRoute,ListSubagentRoutes}`. Error kinds map to gRPC codes (invalid → `InvalidArgument`, not found → `NotFound`, denied → `PermissionDenied`, limit → `ResourceExhausted`, unavailable → `FailedPrecondition`, which the runner does not retry). Calls are idempotent per `(run_id, call_seq)`.

### Asking another chat (`subagent ask` / `answer`)

Any chat of a spawn tree can ask any other chat of the same tree (an ancestor, sibling, descendant or the root, never itself) a question and block until that chat answers. Chats are addressed by chat id, never by role or agent name: find ids with `subagent tree` (a chat's own id is `$ASGARD_CHAT_ID`). The tree is derived only from the runner-stamped caller chat, so a chat of another tree (or an unknown id) is refused with the same not-found error. Topics are layered on top by the [routing table](#routing-table-subagent-route): `subagent ask --topic <t>` resolves a topic to a chat id and then behaves exactly like `--to`.

*   **Ask.** `subagent ask --to <chat-id> [--timeout 90s] -- <question>` creates a question with an id (`qid`, a uuid v7) and delivers it like `send`: injected into the target's running turn or idle-held run, otherwise queued behind its turn or started as a resumed turn (a `done` or `failed` target is restarted; a `killed` or stopped one is an error). The message is one prefix line the web UI parses, the question text and a last line naming the answer command: `[question <qid> from <agent> <chat-id> (<label>)]` / text / `Answer with: subagent answer <qid> -- <text>` (`(<label>)` is omitted when the asker has none). The same announcement rules as `send` apply: only an injected mid-turn delivery wakes the target's blocked `subagent wait` (`woken_by_message`, sender `agent <name> <chat-id> (<label>)`). The call then blocks, event driven, until the answer or the timeout (default 90s, capped at 300s server side). The agent CLI's own tool/command timeout must be longer than `--timeout` (Claude Code's Bash tool kills a command at 120s by default, hence the 90s default); a CLI that dies while blocked loses nothing, see Answer. An answer is printed to stdout (exit 0). At the timeout it prints `pending <qid>` (JSON `{"qid":..., "state":"pending"}`) and exits with the new code **3** ("still waiting"); the question stays open.
*   **Resume.** `subagent ask --resume <qid> [--timeout ...]` keeps waiting for a question this chat asked: it returns at once when the answer already arrived, otherwise blocks again. Only the asker chat can resume its own question. A question has at most one blocked call: a newer `--resume` of the same qid replaces the one still blocked, which fails with a "replaced" error.
*   **Answer.** `subagent answer <qid> -- <text>`: only the chat the question was addressed to can answer, and only once (a second answer is an error). When the asker is blocked in `ask`/`--resume` on it, the answer goes to that call and nothing else is delivered. When it is not (the ask timed out, or its turn ended), the answer is stored for the next `--resume` and is also delivered to the asker chat through the normal delivery path as `[answer <qid> from <agent> <chat-id> (<label>)]` + text (injected, queued or started, with the same wake rule), so it is not lost when the asker never resumes; if that delivery fails the answer is only stored (`delivery: stored`). A blocked call whose CLI died (or whose tool timed out) is not cancelled: it keeps running until its own timeout (default 90s, cap 300s) so a transport retry can still attach to it (the hub keeps runs across runner reconnects). The backend counts the RPCs attached to a call only to decide whether its result was delivered. An answer handed to a call whose result then reaches no attached RPC (also one that arrives exactly as the run ends) is taken back: it stays stored for `--resume`, is delivered as the message above, and the call's cached response (per `(run_id, call_seq)`) is rewritten to `pending <qid>`, so a retry of the same call does not return the answer a second time.
*   **`subagent questions`** lists the open questions addressed to the caller (qid, from, age, first line) and the caller's own pending questions (qid, to, `pending`, or `answered` when the answer arrived but was not picked up yet).
*   **Store and lifecycle.** Questions live in memory in the backend: a backend restart drops all open (and stored answered) questions, and the asker's `--resume` then fails with a not-found error. The store is bounded: at most 8 open questions per asker and 64 per spawn tree (a further `ask` is refused with a limit error), at most 2048 entries in all, answered and cancelled entries are dropped after 1h and a question nobody answers is cancelled after 24h. When a chat is killed or stopped (also an idle one, through `subagent kill` or a stop cascade; the error reads `target <id> was killed`), archived or deleted (`was archived` / `was deleted`), a blocked ask toward it fails at once and the questions it asked are cancelled (a later answer to one is an error). When a chat's run ends for good without answering (no queued message at all, parked for a runner reconnect or not; an idle-held parent's turn ending is not an end; a question still being delivered is skipped, and one injected into a run that ended meanwhile is cancelled right after the delivery), its open incoming questions are cancelled with `target <id> finished without answering; ask again or ask someone else`: blocked asks fail at once and `--resume` reports it. Calls are idempotent per `(run_id, call_seq)`, so a transport retry of `ask` returns the same result and creates no second question. Blocking calls (`ask`/`--resume` and also `wait`) share their own cap of 128 concurrently blocked backend calls out of the 256 in-flight slots, and 32 per spawn tree, so a tree of waiting agents cannot starve other trees, `ask-user`, `call-peer` and the short calls (excess calls get a resource-exhausted error: `too many blocked ask/wait calls in this spawn tree; end some waits or retry in a few seconds`, or `... on this backend; retry in a few seconds` for the global cap).
*   **Fan-out cap.** Starting a resumed turn of an idle child through `ask` counts toward its parent's running-children cap like `send` (a limit error when four siblings already run); the question is then not left open. Delivering to a running or idle-held chat starts nothing and is not capped.

**Deadlock analysis.** A writable asker may hold the checkout lock (for example a writable subagent that took its ancestor's lock while the ancestor waits in `subagent wait`), and it is blocked in `ask` and cannot let go. The answer can only come if delivering the question does not need that lock:

1.  *Target running with a CLI that takes live input (claude, agy):* the question is injected into the live turn, which takes no directory lock. If the target's agent config lists a CLI that cannot inject (opencode, simplest), or the inject fails (the backend learns it from the answer to the delivery and checks again, then takes the queued question back), the question is queued behind the running turn, and the target must re-enter its lock for it. A lead that waits in `subagent wait` for a writable descendant that holds the checkout cannot re-enter until it lets go, so this case is treated like case 3 and fails fast when that descendant is the asker or stuck on it.
2.  *Target idle-held* (a parent between turns, waiting for its subagents, marked waiting in the lock manager): injection also takes no lock, but it first has to clear the target's waiting mark, and that is refused while a writable descendant holds the checkout (the `descendant_holds_checkout` rule: the message is queued instead and would only run after the hold ends). If that descendant is the asker or a chat above it that is stuck on it, the question could never be answered: `ask` fails fast.
3.  *Target needs a new turn* (not running, not idle-held: `done`, `failed`, or already queued for the lock; or a running one that cannot take the inject, case 1): the new turn takes the checkout lock like any run (or re-enters its own, which waits for descendants that hold it). The backend asks the lock manager who would block it right now (honoring the bypass of a waiting ancestor and the FIFO queue). If that holder is the asker, or an ancestor of the asker that is stuck on it, `ask` fails fast with `target <id> cannot start a turn while <holder> holds the checkout; ask a running agent or end your turn with the question` and creates no question. An ancestor is stuck when it waits for its subagents (marked waiting), when its turn ended with the lock parked, or when it is itself blocked in an ask toward a chat of the asker's chain; an ancestor that is merely busy running will finish or start waiting, so the question is delivered and waits for it (bounded by the timeout). A holder outside the asker's chain is independent and likewise only delays the answer.
4.  *Readonly targets:* a `--readonly` spawn takes no lock at all, so it is always fine. An agent with `lock_mode: readonly` takes a shared lock, which still conflicts with an exclusive holder, so it is treated like a writable target by the check above.
5.  *Cycles:* an agent blocked in `ask` cannot answer. `ask` is refused (`... leads back to you`) when the target is itself blocked in an ask whose chain of targets leads back to the asker (A asks B while B waits on A, or A, B, C in a ring); the wait-for graph is the set of open, blocked questions in the store.

A fail-fast refusal is permanent for the situation: the asker should ask a running agent, or end its turn with the question as its output.

### Routing table (`subagent route`)

A routing table tells an agent whom to ask about what. It maps a **topic** to one specific **instance** (a chat id), never to a role, because the same role can appear several times in one flow. Orchestrating agents maintain it at runtime when they spawn others; Asgard provides the tool, a default entry and a spawn-time summary.

*   **Entries.** `subagent route add --topic <t> --to <chat-id> [--note <text>]` writes an entry on the caller's own chat. A topic is `[a-z0-9][a-z0-9._:-]{0,63}`; a chat holds at most 32 entries and a note is at most 200 bytes, one line, without control characters. `--to` must be a chat of the caller's spawn tree (any position; the caller itself is allowed). Adding a topic that already exists on that chat **overwrites** it: one instance per topic, latest wins. `subagent route rm --topic <t>` removes the entry on the caller's own chat only; entries of ancestors are never touched. Any chat of a tree may run these, readonly ones included: they only touch the caller's chat, whose identity is the runner-stamped one.
*   **Scope and resolution.** `subagent route list [--json]` shows the effective table: walk from the caller up through its ancestors to the root; for each topic the nearest definition wins, and the caller's own entries also apply to itself. Each row has the topic, the target (chat id, agent, label, state), the chat where it is defined and the note. Sibling subtrees are independent, so two instances of the same role in different subtrees each resolve a topic to their own instance.
*   **Default entry.** `user` resolves to the root chat of the tree. It is implicit: `list` shows it as defined at `(default)`, and an explicit `user` entry overrides it (for that chat and everything below it).
*   **Asking.** `subagent ask --topic <t> -- <question>` resolves the topic through the effective table and then behaves exactly like `--to <resolved id>`; the CLI prints `asking <id> (<agent>/<label>) for topic <t>` on stderr before it blocks (it looks the topic up with `route list` first; when that is not possible the line is printed from the ask's response), and a refusal after resolution names the topic and the chat it resolved to. An unknown topic is an error that lists the available topics; a topic that resolves to the caller is an error (`you are the route for <t>; decide yourself`).
*   **Archived and deleted targets.** A route whose target chat is archived shows state `archived` in `route list` and in the spawn block as `(archived)`; `ask --topic` and `ask --to` refuse an archived target (`target <id> is archived`), so an escalated ask-user to one is denied. A target that no longer exists shows `gone` / `(gone)`. Re-route the topic with `route add`.
*   **Persistence.** Entries are rows of the `chat_routes` table (primary key `(chat_id, topic)`, created by the normal AutoMigrate) and survive a backend restart; they are deleted with their chat, and entries that point at a deleted chat are deleted too. The effective table is read with one recursive ancestor query plus one query for the routes of those chats (and one for the targets' rows).
*   **Spawn-time injection.** `subagent spawn` appends a delimited block to the child's first prompt: its own chat id, its parent's id, the effective table as the child sees it (the parent's entries and the default `user` entry) and the two usage lines `subagent ask --topic <t> -- "<q>"` and `subagent route list`. It starts with `--- asgard routing (set at spawn; ...` and ends with `--- end routing ---`; labels, agent names and notes are flattened to one line and any `---` in them is rewritten, so they cannot forge the delimiters. The table can change after the spawn (an ancestor may add or remove entries), so `subagent route list` is the source of truth, not the block.
*   **Recommended topics.** A convention, not enforced: `user` (the person; the default), `design` (architecture and layout decisions), `scope` (what is in or out of the task), `build` (building, running and fixing the code), `review` (code review findings). A template an orchestrator can follow right after spawning its helpers:

```bash
subagent route add --topic design --to "$ARCHITECT" --note "layout and API decisions"
subagent route add --topic scope  --to "$ASGARD_CHAT_ID" --note "what is in or out of the task"
subagent route add --topic build  --to "$BUILDER"
subagent route add --topic review --to "$REVIEWER"
```

### Workspace

*   **Shared checkout.** A subagent works in its parent's checkout: the same run directory, or the same [git worktree](#3-git-worktree-isolation-opt-in-per-chat) if the root chat opted into one. The worktree is owned by the root chat of the spawn tree (`StartRun.worktree_chat_id`); children get no per-subagent worktree, no merge plan, and must not merge. Only the owner merges with `asgard-merge`.
*   **`--readonly`.** The checkout is mounted read-only in both sandboxes (agent and `fakebashd`) and the run takes no directory lock, so any number of read-only children run in parallel.
*   **Writable children** (the default) take the normal checkout directory lock, so they serialize and show as `queued` while they wait. A child may take the lock held by its ancestor only while that ancestor is waiting for its children (inside `subagent wait`, or idle-held, see below); at any other time the ancestor keeps the lock and the child waits. While a descendant holds the checkout the ancestor cannot start a new turn. A wait that returns while a child is still running (early wake on a message, timeout, `--any`; see Pull) can leave such a descendant holding the checkout while the parent's turn continues; the wait result then names it in `checkout_held_by` and the parent must not modify files until it calls `wait` again.
*   **`/shared`.** One scratch directory per spawn tree (`/session-data/shared/<root-chat-id>` on the runner, `StartRun.shared_chat_id`) is mounted read-write at `/shared` in both sandboxes of every run in the tree, including read-only ones. `/tmp` is private per chat, so anything another agent must read goes under `/shared`. It is only reclaimed by the orphan sweep.

### Reporting back

*   **Push.** When a child finishes, the backend injects ``[subagent <id> (<label>) finished: <state>] <summary>; full output: see `subagent status <id>` or /shared`` into the parent's running turn, or, if the parent is not running, starts a turn with it. The label is omitted when the child has none, and the summary is a tail of at most 300 bytes (omitted when there is no output). Several finishes are coalesced. A `send` to a finished child whose `session_mode` is `fresh` starts it without prior context. Messages sent by `subagent send` and `subagent reply` appear as user messages prefixed `[message from parent agent <name>]` and `[message from subagent <id> (<label>)]`.
*   **Pull.** `subagent wait` blocks (event driven; the timeout defaults to 90s, kept below the tool timeout of the usual agent CLIs, and is capped at 300s per call; an explicit `--timeout 300s` still works where the CLI allows it) until the named children finish. A child the parent is waiting on is reported through `wait` instead of also being pushed. `wait` also returns early when a message from another agent is injected into the waiting run's live turn (a `subagent reply` from a child; a `subagent send` from the parent, for a child that is itself inside `wait`): the result reports the child states as usual plus `woken_by_message: true` (JSON; `message_from` names the senders) and, in text, a `note: a message from <sender> arrived; read it, then call wait again` line, exit code 0. The message itself is injected into the turn exactly as without a wait. Only an injected delivery wakes: a message that was merely queued (opencode/simplest, or an inject that failed) runs as a later turn, so there is nothing to read now and the wait keeps blocking. The wake is a generic per-chat, per-run inbox signal: several messages before the wait returns count as one wake, a wait only wakes for messages injected into its own run (a `call-peer` nested run of the same chat does not wake the outer wait), and an injected message that no wait reported yet (and that did not start a new turn of an idle-held chat, which reads it anyway) is kept as an unread record (senders plus a sequence number) until a wait consumes it or the chat's run starts or ends, so a `wait` called right after the message returns at once with the note. Finish notices are not messages (they are reported by `wait` or pushed as before). Whenever a wait returns while a waited child is still running (early wake, timeout, or `--any`), the parent's turn goes on while the child keeps running: if a writable descendant took the checkout under the waiting mark and still holds it, the wait result adds `checkout_held_by: <child id>` and the text note `a writable subagent <id> holds the checkout; do not modify files, reply/send and wait again`; the parent should only read, `reply`/`send`, and call `wait` again (a re-wait takes the waiting mark back).
*   **Suppression.** Nothing is reported for a kill issued by the parent itself or by a cascade. A chat the user stopped stays stopped: a notice that would have been pushed is recorded as a `SUBAGENT_NOTICE` activity in the transcript instead, until the next user message. Stopping an idle chat also clears its message queue. Stopping a chat, or killing a child, cascades to all descendants.

### Keeping the parent alive

A claude or agy CLI normally exits when its turn ends. While a parent has live children, the backend sends `RunControl{hold}` over the run stream; the runner relays it to `aw` on a separate `control.sock` (next to `inject.sock`) and `aw` keeps the CLI's input open, so a finish or reply can arrive as a new turn of the same run. `release` lets it end once children are done. An idle hold is bounded by `ASGARD_SUBAGENT_HOLD_IDLE` (Go duration, default `30m`). While idle-held the chat's agent status in the database stays `completed`; the SSE `status` event carries `{"isRunning":false,"waitingSubagents":true}`, and a message to the chat is injected (`202 {"status":"accepted","injected":true}`). A hold that never reaches the CLI only means the run ends at the end of its turn. opencode and the simplest wrapper cannot take injections: their parent run ends normally and each notice starts a queued turn. `InjectResult.idle_gen` lets the backend tell whether a turn-active/idle report from `aw` predates an injected message.

### Web UI

Subagent chats are nested (collapsibly) under their parent in the sidebar with label, agent, read-only/writable and state badges; a subagent chat has a breadcrumb back to its parent. A parent chat has a Subagents panel (open / kill) fed by the `subagent` SSE event, and shows "waiting for subagents" while idle-held, with its composer still usable. Messages between parent and child get a from-parent / from-subagent badge, and questions and answers (`[question <qid> from ...]`, `[answer <qid> from ...]`) a question-from / answer-from badge, and `SUBAGENT_NOTICE` activities render as a subtle notice.

### API surface

Artifacts of subagents are visible without opening each child chat. A subagent is a chat of its own, so its `/tmp` and `/session` artifacts show in its own artifact drawer. A write to `/shared/...` is an artifact like one to `/tmp` when the run has the tree's directory mounted (viewer path `/shared/<rel>`; a host path under `/session-data/shared/<root>` is mapped back to it). The single-chat session JSON adds `hasShared` (the chat runs with a `/shared` directory: a subagent, a chat with subagents, or a team agent's chat) and `subagentArtifacts: [{chatId, label, agent, artifacts, truncated?}]` for every descendant of the chat (at most 500 newest artifacts each, `truncated` says when it applied) (the child's `spawnLabel`, or its title, names the source), and every ancestor's SSE stream carries a `subagent_artifact` event `{id, label, agent, artifacts}` when a descendant records artifacts. The web UI merges them into the parent's artifact list, labelled `[label] path`: per-chat paths open with the child's session id (its own `/tmp` and `/session`), `/shared` paths with the viewed chat's id. The file explorer gets a `/shared` root for chats of a spawn tree.

Session JSON (`GET /api/sessions`, single get) adds `parentChatId`, `spawnedByAgent`, `spawnLabel`, `spawnReadonly`, `subagentState`, and (single get only) `waitingSubagents`. The parent's SSE stream carries a `subagent` event `{id, state, label, agent, readonly, seq}` whenever a child's state may have changed. Send Now can answer `{"injected":false,"reason":"descendant_holds_checkout"}`: the chat is waiting between turns for its subagents and one of them holds the checkout, so the queued message stays queued.

### Known limitations

*   The session list and search return children as flat entries (only the sidebar nests them by `parentChatId`).
*   A label containing `]` breaks parsing of the `[subagent <id> (<label>) ...]`, `[question ...]` and `[answer ...]` prefixes the web UI strips from inter-agent messages.
*   Open questions are kept in memory only: a backend restart drops them (see [Asking another chat](#asking-another-chat-subagent-ask--answer)). A blocked `ask` holds its run's callback until the answer or the timeout (default 90s, cap 300s), so a long wait is a series of `ask --resume` calls (exit code 3 between them). The target agent's CLI classes are only known from its agent config (`cli` list) and from failed injections, so a first ask to a non-injecting lead is sent and taken back rather than refused up front.
*   A read-only child in a worktree run cannot browse the owner's unmerged commits through git (their objects are in the owner's private object directory).
*   `aw` and the runner must come from the same image: holds use `control.sock` and `InjectResult.idle_gen`, which an `aw` from an older image does not provide.
*   `/shared` is not removed when the spawn tree ends, only by the orphan sweep.
*   The early-wake note of `wait` needs a runner that relays `woken_by` (and `checkout_held_by`). An old runner with a new backend still returns early but without the note or the `woken_by_message` field, so the agent just sees a wait that returned with children still running.

## Workflow Orchestration Engine

Asgard includes a DAG-based workflow engine (backend/lib/workflow) that orchestrates multi-step AI development pipelines combining autonomous coding agents, raw LLM calls, shell commands, and human-in-the-loop approvals.

### Key Capabilities
- **Fork-Join Parallel Scheduling**: Concurrently executes independent DAG nodes and aggregates results.
- **Heterogeneous Node Types**:
  - `agent`: Runs CLI-based coding agents (e.g. `agy-coder`) with session policy inheritance (`inherit` or `fresh`). Agent nodes take no `prompt` field; each agent is single-responsibility (one agent per node role, no cross-node reuse) with its instructions in `AGENTS.md`. The node marked `entry: true` receives the raw user input as its prompt; other fresh nodes get a kickoff directive and work off files produced by earlier nodes; resumed sessions get a follow-up directive. Scratch files in `AGENTS.md` use `/tmp/...` paths directly (the session tmp directory is bind-mounted at `/tmp` inside the sandbox); persistent per-chat files can use `/session/...` (bind-mounted from `/session-data/sessions/<chat-id>`).
  - `command`: Executes sandboxed or direct bash shell commands.
  - `llm`: Invokes raw LLM models (e.g. `gemini-3.5-flash`) for fast classification or summarization.
  - `human`: Pauses workflow execution for user review via WebUI / AskUser, persisting state across server restarts.
- **Smart Edge Conditions & Join Rules**:
  - `when`: Dot-notation expressions (e.g. `nodes.build_cmd.exit_code != 0`) to trigger conditional repair or fallback branches. Node result fields addressable in expressions: `status`, `exit_code`, `output`, `error`, `skip_reason`, and `loop_iteration.<loop_id>` (the owning loop's iteration counter snapshotted when the node settled).
  - `join: always`: Runs summary or clean-up nodes regardless of upstream skips or failures.
- **Declarative Loop Primitives (`loops`)**: First-class circuit breakers for self-healing pipelines while keeping the flat DAG architecture. Loops are declared as top-level metadata with per-edge counting markers:
  ```yaml
  max_node_executions: 500        # optional global per-node execution cap (default 100)

  loops:
    - id: fix_loop                # unique loop identifier
      nodes: [review, verdict, fixer]   # member nodes of the loop scope
      max_iterations: 5           # iteration quota (> 0 with on_exhausted)
      on_exhausted: fix_fallback  # node activated when the quota is exhausted (must not belong to any loop)

  nodes:
    - id: fixer
      depends:
        - node: verdict
          when: "nodes.verdict.exit_code == 0"
          counts_loop: fix_loop   # consuming this edge increments the loop counter
                                 # (and resets all descendant loop counters);
                                 # on exhaustion the re-entry is suppressed and
                                 # on_exhausted is activated instead
        - node: fix_fallback
          when: "nodes.fix_fallback.output == 'Retry (reset counter)'"
          resets_loop: fix_loop   # consuming this edge resets the loop counter
  ```
  - Counting edges fire when they drive an enqueue: conditional edges when their `when` matches, unconditional edges when the parent succeeded (or `join: always` allows it). A no-op re-entry (target already queued/running) never consumes an iteration.
  - Loop counters are persisted in `WAITING_HUMAN` snapshots and re-seeded on resume, so circuit breakers survive server restarts. Prompts and commands can interpolate the current counters via `${loops.<id>.iteration}`.
  - An `on_exhausted` target is an orphan: it has no static in-edges, is excluded from initial roots, and — when the quota is never exhausted — is swept to `SKIPPED (NEVER_ACTIVATED)` at settlement so happy paths stay `COMPLETED`. All human nodes (including those in loops, on_exhausted targets, and parallel branches) support concurrent execution. When a loop has no `on_exhausted`, a quota breach fails the re-entry target and settles the run `FAILED` (fail-closed). A reply containing "abort" from an activated `on_exhausted` human node settles the run `CANCELED`.
- **Command Exit Code Whitelist (`allowed_exit_codes`)**: Unix commands use non-zero exits for ordinary boolean results (e.g. `grep` exits 1 on no match). Command nodes can whitelist such codes as success:
  ```yaml
  - id: check_pending_steps
    type: command
    command: "grep -q 'status: pending' ${tmp_dir}/plan/todo.yaml"
    allowed_exit_codes: [0, 1]   # 1 is a normal, routable outcome here
  ```
  The real exit code is always preserved in the node result (success or failure), so downstream `when` edges route on the precise value; codes outside the whitelist settle the node `FAILED`. Only `type: command` nodes may declare the whitelist.
- **Sandbox-Friendly Workspaces**: Isolates intermediate step files under `tmp_dir` (defaults to `/tmp/${session_id}`).
- **Heterogeneous Model Pairing (`model_pairings`)**: Guarantees that a review node never reviews same-source model output silently. Each group maps every CLI target an actor agent may resolve to (its `cli:` list, quota fallback included) to an ordered reviewer fallback list; when the reviewer executes, the engine resolves the group's most recently completed actor's actually-used target and picks the first paired reviewer target with more than 10% quota remaining — per iteration, so mid-loop model drift re-pairs automatically. Every actor `cli:`-list target must be covered by a `pairs` key — the engine enforces this before executing any node (and `agent-validate` reports coverage gaps statically). A reviewer list should end with a pay-per-request target (the quota layer treats PPR as unlimited) so the fallback always terminates. If all paired reviewer targets are exhausted the run suspends (`WAITING_HUMAN`, options: wait / force a target / cancel) instead of silently reviewing with a same-source model; an unresolvable pairing key fails the node closed (`pairing key not found: <cli>/<model>`). A node-level `model:` override bypasses pairing entirely. See [examples/workflows/model-pairing.yaml](examples/workflows/model-pairing.yaml):
  ```yaml
  model_pairings:
    - id: code
      actors: [coding_agent, fix_agent]     # node ids whose output is reviewed
      reviewer: code_review_agent           # governed node (ignores its own cli: list in-workflow)
      pairs:                                # one entry shown; see the example for the full table
        - actor: {cli: agy, model: gemini-3.8-flash-low}
          reviewer:
            - {cli: opencode, model: zai-coding-plan/glm-5.3/high}
            - {cli: openrouter, model: anthropic/claude-sonnet-5}  # PPR tail
  ```
  Actual per-node `(cli, model)` selections (including fallbacks and pairing skips) are surfaced via node status events and persisted node states.

### Example Workflows (`examples/workflows/`)
Ready-to-use workflow definitions are located in [`examples/workflows/`](examples/workflows/):
- **[build-and-fix.yaml](examples/workflows/build-and-fix.yaml)**: Runs code generation, executes build checks, and conditionally triggers a fix agent if the build fails.
- **[human-in-the-loop.yaml](examples/workflows/human-in-the-loop.yaml)**: Generates a plan, pauses for human approval, uses a lightweight LLM classifier to parse natural language feedback, and conditionally proceeds with code execution.
- **[model-pairing.yaml](examples/workflows/model-pairing.yaml)**: Codes, reviews, and fixes with heterogeneous model pairing — the reviewer's model is dictated per iteration by the target the actor actually used.
- **[parallel-review.yaml](examples/workflows/parallel-review.yaml)**: Concurrently runs security and performance review agents and consolidates their reports.

### Validating Workflow & Agent Definitions (`agent-validate`)
Use the `agent-validate` CLI utility to validate workflow YAML syntax, DAG topology (cycle detection), edge expressions, and agent configs:

```bash
# Validate a standalone workflow definition
go run ./cmd/agent-validate ../examples/workflows/build-and-fix.yaml

# Validate an agent directory containing config.yaml & workflow.yaml
go run ./cmd/agent-validate ../.agents/agents/my-workflow-agent/
```

## API Endpoints

Asgard serves an HTTP REST & SSE API for agent orchestration, real-time events, team discovery, and system management:

### 1. Agent Execution & Real-Time Events API
*   **Trigger Execution** (`POST /api/agents/{agent_id}/message`): Triggers single agent or workflow execution. Returns `202 Accepted` asynchronously by default; supports `?wait=true` synchronous mode for CLI consumers (e.g., `call-peer`). With a `runner` section configured, every run executes on the runner the chat is bound to: the body must carry `runnerId` for a chat that has no runner yet (400 otherwise, 400 for an unknown runner), the binding is immutable (a different `runnerId` is `409`), and an offline runner answers `503` (queued messages stay queued and resume when the runner reconnects). `POST /api/sessions` accepts `runnerId` the same way.
*   **Queue** (`GET|POST|DELETE /api/sessions/{id}/queue`, `PATCH|DELETE /api/sessions/{id}/queue/{messageId}`): messages sent while the agent runs wait in a per-session queue (at most 3) and run in order afterwards.
*   **Send Now** (`POST /api/sessions/{id}/queue/{messageId}/send-now`): tries to inject a *queued* message into the turn the session's current agent is running (mid-run injection via `Hub.Inject`; supported by the claude and agy CLIs). The message is claimed from the queue atomically first, so the queue consumer cannot also run it. `200 {"injected":true,"queue":[...]}` means the CLI accepted it: it is now a normal user message in the transcript and no longer queued. `200 {"injected":false,"reason":"not_running"|"not_supported"|"failed"}` is not an error: the message stays queued at its original position (restored with its original id and `createdAt`; a restore is exempt from the 3-message limit so a message is never lost, and is retried a few times on database errors) and the consumer is restarted. `not_running` with no active run leaves the queue untouched. If the restore itself still fails, the response is `500` (not `200`), the message text is added to the transcript as an `error` message so the user can resend it, and the queue event shows the true queue. `404` if the message is no longer queued; `400` for workflow agents. The call can take up to about 6 seconds. In the web UI this is the "Send now" button on each queued message card (hidden for workflow agents); the default for a message sent while an agent runs stays "enqueue".
*   **Real-Time Events Stream** (`GET /api/sessions/{session_id}/events`): Server-Sent Events (SSE) stream for real-time `SessionEvent` delivery (messages, activities, artifacts, status, done, and `subagent` for child state changes, see [Subagents](#subagents)) with `Last-Event-ID` reconnection catch-up.
*   **Workflow command nodes** run on the chat's runner (`RunnerService.RunCommand`), in the same bubblewrap + `fakebashd` sandbox as agent commands; the backend never executes them for a runner-bound chat. The runner resolves the working directory beneath its allowed roots (symlinks and `..` that leave them are refused), streams stdout/stderr with byte offsets (the backend transparently resumes a reset stream by `request_id` and offsets, without re-running the command), enforces `timeout`, kills the whole process group when the node is cancelled, and reports `output_file` as an artifact. The sandbox is the default and fails closed: if the runner's sandbox setup is not ready the node fails. A node with `sandbox: false` runs only if the runner's operator started it with `-allow-unsandboxed-commands` (or `ASGARD_RUNNER_ALLOW_UNSANDBOXED_COMMANDS=1`); this is insecure and meant for development, and a request can never enable it. In sandboxed commands `${tmp_dir}`/`${session_dir}` of the chat's default directories expand to `/tmp` and `/session`; in unsandboxed ones to `${ASGARD_TMP_DIR}`/`${ASGARD_SESSION_DIR}` (the runner's own paths).
*   **List Agents** (`GET /api/agents`): Returns metadata and supported models of all loaded agents. `?runner=<id>` lists what that runner can run (global agents plus the runner's own).

### 2. Workspace & File Browsing API
*   **Workspace File Content** (`GET /api/v1/workspace/file`): Retrieves authorized file content or media streams (`?raw=true`) from session workspace, session tmp, or session `/session` directory. Supports `session_id`, `path`, and optional `scope` (`tmp`, `session`, `shared`, or `workspace`) disambiguation parameters. `/shared/...` (or `scope=shared`) reads the spawn tree's [`/shared`](#subagents) directory; it is authorized by an artifact of any chat in the tree.
*   **File Content** (`GET /api/files/content`): Reads workspace, session temporary, or session `/session` file content with metadata. Supports `session_id`, `path`, and optional `scope` (`tmp`, `session`, `shared`, or `workspace`).
*   **File Tree** (`GET /api/files/tree`): Lists directory contents and files within session workspace, session tmp, or session `/session` directory. Supports `session_id`, optional `path`, and optional `scope` (`tmp`, `session`, `shared`, or `workspace`). `path=/shared` (or `scope=shared`) lists the spawn tree's `/shared` directory.
*   **File Search** (`GET /api/files/search`): Searches for files by query inside session workspace, session tmp (`/tmp` prefix), and session directory (`/session` prefix), followed by the spawn tree's `/shared` files (`/shared` prefix) when the chat belongs to one; `scope=shared` searches only `/shared`.
*   **The `shared` scope.** `/shared/<rel>` (or `scope=shared`) resolves, on the chat's runner, to `/session-data/shared/<root chat id>` where the root is derived by the backend from the requested session (`Server.spawnRoot`, the topmost chat left when a parent was deleted; never from a request parameter), so a chat can only ever reach its own tree's directory and any chat of the tree reads the same files. It is read-only through the file API, refuses `..` and symlink escapes like `/tmp` and `/session`, and a chat whose tree has no `/shared` directory gets `404`. An explicit `scope=tmp|session|workspace` wins over a `/shared/...` look-alike path. On the wire it is `FILE_SCOPE_SHARED` with `session_id` set to the root chat (and `SearchRequest.scope`); runners must be upgraded together with the backend for `/shared` (an older runner ignores the scope, and the backend drops search hits that are not under `/shared/`).

### 3. Git Worktree Isolation (opt-in per chat)

By default two chats cannot work in the same directory at once: the directory lock (`backend/lib/dirlock`) is exclusive. An agent can offer **git worktrees** so that chats working in one repository do not wait for each other:

```yaml
# agent config.yaml
worktree:
  enabled: true
  root: /workspace/src/wt   # where per-chat worktrees are created
```

`root` must not overlap any `run_dirs` entry or read-write mount (so the worktree and the main checkout are different lock paths), `lock_mode: readonly` agents cannot enable it, and no read-write mount may cover a run directory (that would hand the agent the main checkout). The web UI shows a "Work in a separate git worktree" checkbox for such agents when a chat is started; `POST /api/sessions` and the first `POST /api/agents/{id}/message` take `"worktree": true`. It is the user's choice, decided when the chat starts and kept for its life (400 if the agent does not offer it or is a workflow agent). The chosen run directory must be the root of a git checkout, otherwise the runner refuses the run. Worktrees need a runner (the option is refused, and not advertised in `GET /api/agents`, without one) and one concrete directory: if the chat names none, the first `run_dirs` entry that is not a glob pattern is used, and the request is refused when there is none.

*   **Who creates the worktree.** The runner, before the agent starts: `<root>/<repo>-<chat-id>` on the branch `asgard/<chat-id>/work`, from the checkout's current `HEAD`. A resumed chat reuses it. The agent's only run directory is the worktree, so the main checkout is never mounted writable.
*   **Locks.** The backend locks the worktree path, not the repository, so a worktree chat runs next to chats that work in the main checkout (and next to other worktree chats).
*   **Sandbox view of git.** The repository's `.git` is read-only; only `worktrees/<name>`, the chat's branch namespace `refs/heads/asgard/<chat-id>` (with its reflog) and a private object directory are writable, and the shared object store is a read-only alternate (`GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`). The agent can commit, amend and rebase, but cannot move `main` or another chat's branch, change the git config, or damage the shared objects. The same bindings apply to the command sandbox (`fakebashd`), where `git` runs.
*   **Merging: `asgard-merge`.** The agent delivers its work by running `asgard-merge` (sandbox tool → runner → backend). The runner asks the backend for the exclusive lock on the **main checkout** (`AgentCallbackService.HoldMergeLock`, a stream that holds the lock until it ends), so a merge queues FIFO with every other chat that holds or awaits that directory, worktree or not, and a non-worktree chat with uncommitted changes in the checkout keeps the merge waiting. Under the lock the runner imports the objects the branch adds (`git pack-objects | git index-pack --strict`, so the agent's private objects are verified before they enter the shared store) and fast-forwards the checkout's branch with `git merge --ff-only`. Everything slow happens before the lock, in the worktree and by the agent: rebase, conflict resolution and the project's checks; the locked part takes a moment. The worktree is kept after a merge so the chat can go on.
*   **Failures are the agent's to fix.** `asgard-merge` exits non-zero and prints what to do for each status: `main_moved` (rebase, re-run the checks, merge again), `dirty_worktree` (commit or discard), `invalid_objects` (recreate the commits), `main_dirty` / `main_detached` (not the agent's to fix: report to the user). The agent contract gets a short worktree section (`AW_AGENTS.md`); the case-by-case guidance comes with the tool output, not the static prompt.
*   **Runner-side git hardening.** The runner's git commands (create, merge) run outside the agent sandbox on a repository other chats may write, so they carry the same hardening as the runner's file-system git API (hooks off, redirecting `GIT_*` variables dropped, dangerous repository config refused), and the worktree's administrative directory, which the agent can write, is validated before any command touches it (`commondir` must still point at the main repository, no symlinks, no `config.worktree`).

Known limitations: the file browser, diff and git push/pull panels of the web UI use the run directory's own `.git` and do not support a worktree (a `.git` file) yet; worktrees are not removed automatically when a chat is deleted (the chat's private objects are, in its session directory; remove a leftover worktree with `git worktree remove` and `git branch -D asgard/<chat-id>/work`); worktree chats need a runner. Between an agent's commit and its merge the objects of its branch exist only in its private object directory, so a `git gc`/`repack` or an `--all` listing run in the main checkout by another chat in that window can report missing objects (the window ends with the merge; the agent never touches the shared store). The main checkout is mounted read-only in both sandboxes of a worktree run (also where an ancestor such as `$HOME` is writable).

### 4. Management & Coordination API
*   **Public Config** (`GET /api/config`): Returns public configuration settings to web clients (including Web Push configuration `firebase_webpush_web`).
*   **Team Discovery** (`GET /team`):
    *   Finds the agent linked to the session queried by chat ID.
    *   Identifies that agent's team configurations.
    *   Returns details on all other agents that belong to the same team.

### 5. Compression Telemetry API
*   **Record Metrics** (`AgentCallbackService.RecordMetrics`, over the runner connection; there is no HTTP endpoint): Ingests batches of `{kind, tokens, bytes}` events reported by `fakebash` and `show-output` as they compress, truncate, or surface command output. The server aggregates them and persists the tally to `~/asgard/data/compression-metrics.json`.
*   **Read Metrics** (`GET /api/compression-metrics`): Returns the aggregated counters rendered by the WebUI compression statistics page: Jev and compass calls, tokens and per-call token averages, compressed outputs, truncations, and `show-output` calls with the raw bytes retrieved. It also derives the **retrieval rate** (show-output calls over compressed outputs), the headline quality signal — the agent calls `show-output` because the summary or classification dropped detail it needed, so a rising rate points at the classifier or summarizer prompt.

## Authentication (required OIDC)

Authentication is **required**: the backend refuses to start without an `auth`
section in `config.yaml`. It provides OIDC/OAuth 2.0 sign-in for the API and the
WebUI.

Sign-in itself is **nearly stateless**: there is no session table and no token
store. The only user-related database state is the `users` table (subject,
name, email, first/last seen) written on login, and the runner assignments
described below. The one piece of on-disk state is the avatar cache in
`~/asgard/data/avatars/`: each user's OIDC `picture` is fetched server-side
(public http/https hosts only, images up to 2 MiB) and served from
`/api/auth/avatar`, so browsers never contact the IdP. It is refetched when the
picture URL changes and has no eviction or TTL. Tokens live in the browser's `localStorage`, are verified
against the provider's JWKS on every request, and the only server-side state is
a short-lived in-memory CSRF `state` map. This means the `state` map is
per-process, so a deployment must run a single replica (or use sticky sessions).

### Configuration

```yaml
# host is the externally reachable base URL. It becomes the OAuth redirect base
# ({host}/auth/callback), and must be an absolute URL when auth is enabled.
host: "https://asgard.example.com"

auth:
  issuer: "https://auth.example.com/application/o/asgard/"
  client_id: "asgard-client-id"
  client_secret: "asgard-client-secret"

  # Which credential the API verifies: "access_token" (default) or "id_token".
  # access_token keeps sessions alive across refreshes (the access token is
  # re-issued, the ID token usually is not); use id_token when the provider's
  # access token is not a signed JWT (e.g. Google).
  token_source: "access_token"

  # Expected "aud" for access_token mode. Defaults to client_id. Providers whose
  # access tokens use another audience (e.g. Keycloak's "account") must set it.
  token_audience: "asgard-client-id"

  # Dot path of the role claim, and the role a user must carry. Both optional:
  # omit required_role to skip role validation entirely.
  role_claim: "roles"
  required_role: "asgard-user"

  # Extra authorization-request parameters for provider-specific requirements,
  # e.g. Google needs these to hand out a refresh token.
  # auth_code_options:
  #   access_type: "offline"
  #   prompt: "consent"
```

Register `{host}/auth/callback` as the redirect URI at the provider.

### Provider notes

This table lists what must be configured for sign-in to work — it is not a
zero-configuration checklist. With `token_source: access_token`, a provider
whose access tokens do not carry `aud=client_id` needs either `token_audience`
or an audience mapper.

| Provider | `token_source` | `token_audience` | `role_claim` | Provider-side setup |
|---|---|---|---|---|
| **Authentik** | `access_token` | default | `roles` (space separated) or `groups` (array) | Add a `roles`/`groups` scope mapping; allow refresh |
| **Authelia** | `access_token` | default | `groups` (array) | Request the `groups` scope and allow it in the policy |
| **Keycloak** | `access_token` | `account`, or add an audience mapper and keep the default | `realm_access.roles` (array) | Audience mapper is recommended; enable `offline_access` for refresh |
| **Dex** | `access_token` | default | `groups` (array) | Configure the `groups` claim |
| **Auth0** | `access_token` | your API identifier | namespaced custom claim | Create an API to define the audience; inject roles via a Rule/Action |
| **Google** | `id_token` | n/a (opaque access token) | none | Nothing; note the ID token is not renewed on refresh, so the session cannot be extended |

### How the API is protected

*   `/api/*`, `/team` and the metrics endpoint require a bearer token. `/api/*`
    requests send it as `Authorization: Bearer <token>`.
*   Channels that cannot set headers — the SSE stream, the TTYD WebSocket
    upgrade and resource loads such as `<img>`/`<iframe>`/`<a href>` — pass
    `?access_token=<token>` instead. Only `GET`/`HEAD` may authenticate this way,
    so a leaked URL cannot be used to mutate state.
*   The WebUI and its assets stay public, as does `GET /api/auth/status`, which
    the frontend uses to discover whether auth is enabled.
*   Status codes distinguish the failure modes: **401** means log in again,
    **403** means the account lacks `required_role` (logging in again cannot
    help), and **503** means the provider is unreachable and the client should
    keep its session and retry.
*   Agent-to-agent calls (`find-peer`, `call-peer`) and the other sandbox calls
    (`ask-user`, metrics) do not use HTTP to the backend at all: they go
    sandbox -> runner (`unix:///fakebash/asgard.sock`) -> backend
    (`AgentCallbackService` over the authenticated runner connection), so they
    are unaffected by the public middleware. The former internal loopback
    listener and its `internal_port` setting are gone (an old `internal_port`
    key in the config file is ignored).

### Security trade-offs

The refresh token is stored in `localStorage`, and the access token is passed in
the URL for header-less channels. Both are deliberate consequences of the
stateless design: any XSS can read the session, and URLs can leak into proxy
logs, browser history and the `Referer` header. Mitigations applied here are
short-lived access tokens with a rotating refresh token and a `Referer-Policy`
style hardening pass. Running behind an authenticating reverse proxy, or moving
to a session-cookie/BFF design, remains the stronger option if the threat model
requires it.

## SSH Agent Integration

Asgard uses standard `ssh-agent` Socket passthrough to allow agents to perform SSH operations (e.g., `git clone`, `git push`) without exposing private keys (`/home/user/.ssh`) inside the sandboxes.

### How it works:
1. The host (or parent container) runs `ssh-agent` and sets the `SSH_AUTH_SOCK` environment variable.
2. The `SSH_AUTH_SOCK` Unix socket is mounted into the Asgard container.
3. Asgard's `bwrap` sandbox automatically passes through `SSH_AUTH_SOCK` into the agent and command execution sandboxes while keeping `/home/user/.ssh` masked with an empty `tmpfs`.

### Syncing SSH keys via etcd (`credentials/ssh/`)

Any filename under `credentials/ssh/` is synced to the runner's `~/.ssh/` (e.g. `huangyu` and `huangyu.pub` referenced by `IdentityFile ~/.ssh/huangyu`), so multiple keys with arbitrary names are supported. A file is treated as a private key (mode `0600`, loaded into `ssh-agent`) when it is not `*.pub`, `config` or `known_hosts` and its content contains a PEM `-----BEGIN ` header. Asgard records the names it wrote in `~/.ssh/.asgard-managed`; files removed from etcd are deleted from `~/.ssh/` on the next sync, and files Asgard did not write are left alone (the one exception: on the first sync after upgrading from a version without the manifest, the old fixed names `key`, `id_*`, `config` and `known_hosts` absent from etcd are swept once). File names must be a single path segment without leading/trailing whitespace or newlines, must not be `.asgard-managed` or end in `.sops.json`; others are skipped.

### Running with Docker Compose:

Ensure your host has `ssh-agent` running and key loaded:

```bash
eval $(ssh-agent)
ssh-add /path/to/your/dedicated_key
```

Then start Asgard via Docker Compose:

```bash
SSH_AUTH_SOCK=$SSH_AUTH_SOCK docker compose up -d
```

## GitHub Account Setup

**Recommended**: Create a separate GitHub account for Asgard to avoid exposing your main account's credentials. If your main account is used and its private tokens leak, an attacker could access all your repositories.

**Alternative**: If you prefer not to set up a separate account, ensure all repositories have:
- Main branch protection enabled
- Require pull requests for all changes

This prevents direct pushes and forces code review even if credentials are compromised.

## License

Apache 2.0
