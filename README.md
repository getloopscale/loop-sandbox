# LoopSandbox

LoopSandbox runs untrusted code in isolated sandboxes. It is a control plane written in Go: an HTTP
API creates sandboxes, runs commands in them, moves files in and out, and destroys them when their
TTL expires. AI agents are the main consumer, so the same operations are also exposed as MCP tools
and through TypeScript and Python SDKs.

## What is in the repository

| Path | Contents |
| --- | --- |
| `cmd/api` | The HTTP API. It also serves the MCP endpoint and `/metrics`. |
| `cmd/worker` | Background process that enforces TTLs, reaps orphaned sandboxes and drains metering events. |
| `cmd/lsb` | User CLI: creates, lists, runs commands in, connects a terminal to, reads the logs of and destroys sandboxes, with only an API key. |
| `cmd/sandboxctl` | Admin CLI: creates tenants and API keys, renders per-tenant Kubernetes manifests, builds Firecracker templates. |
| `cmd/lsb-agent` | Agent that runs inside a Firecracker guest and serves exec and file requests over vsock. |
| `internal/` | Domain, application services, runtime drivers, persistence, queue, auth. |
| `api/openapi.yaml` | OpenAPI description of the core REST surface. |
| `migrations/` | SQL migrations, embedded in the API binary and applied at startup. |
| `sdk/javascript`, `sdk/python` | Client SDKs. |
| `deployments/` | Docker Compose files, a Helm chart and a Terraform reference for EKS on bare metal. |

## Runtime drivers

`LOOPSANDBOX_DRIVER` selects how a sandbox is isolated. It has no default: the API and the worker
refuse to start when it is empty or names a driver they were not built with.

| Driver | Isolation | Requirements |
| --- | --- | --- |
| `container` | A hardened Docker container: non-root user, all capabilities dropped, `no-new-privileges`, read-only root filesystem, no network, CPU, memory and PID limits. | A Docker daemon |
| `firecracker` | A Firecracker microVM, with exec and file operations served by `lsb-agent` over vsock. | `/dev/kvm` and the assets fetched by `make fc-assets` |

The standalone worker accepts `container`. The `firecracker` driver keeps its microVMs in
the memory of the API process, so with that driver the API runs the worker loops itself and you
start no separate worker.

The tests use a `fake` driver that isolates nothing. It is compiled only with `-tags fakedriver`,
so the published image and a plain `go build` do not contain it.

Drivers do not support the same operations. `GET /v1/capabilities` reports what the running
deployment supports, and a route outside that list answers 501. The table is the result of
`make conformance` on 2026-11-20:

| Capability | `container` | `firecracker` |
| --- | --- | --- |
| `exec`, `files` | yes | yes |
| `exec_stream` | yes | yes |
| `file_ops` (stat, mkdir, move) | yes | yes |
| `file_watch` (directory events) | yes, with `LOOPSANDBOX_AGENT_BIN` | yes |
| `processes` (background commands) | yes, with `LOOPSANDBOX_AGENT_BIN` | yes |
| `logs` (output of background processes) | yes, with `LOOPSANDBOX_AGENT_BIN` | yes |
| `metrics` (CPU and memory per sandbox) | yes | yes |
| `sessions` (code interpreter) | yes, with `LOOPSANDBOX_AGENT_BIN` | yes |
| `pty` (terminal) | yes, with `LOOPSANDBOX_AGENT_BIN` | yes |
| `network` (outbound internet with `allow_out` and `deny_out` rules) | yes, with `LOOPSANDBOX_CONTAINER_NETWORK` | yes, with `LOOPSANDBOX_FC_JAILER` and `LOOPSANDBOX_FC_NETWORK` |
| `fork`, `pause` (also automatic, with `auto_pause_seconds`) | no | yes |
| `snapshots` (named, memory and disk) | no | yes |
| `volumes` | no | yes, one per sandbox, mounted at `/workspace/<name>` |
| `session_stream` | no | no |
| `browser` | no | no |

## Quick start

You need Go 1.26 or newer and Docker. The steps below start PostgreSQL in a container and run the
API on the host with the `container` driver.

```sh
docker run -d --name loopsandbox-pg \
  -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=loopsandbox \
  -p 5432:5432 postgres:16-alpine

go build -o bin/api ./cmd/api
go build -o bin/sandboxctl ./cmd/sandboxctl

LOOPSANDBOX_DRIVER=container ./bin/api
```

The API applies the migrations on startup and listens on `:8080`. In another terminal, create a
tenant and an API key. The key is printed once.

```sh
./bin/sandboxctl tenants create --name local
./bin/sandboxctl api-keys create --tenant <tenant-id>
export LSB_API_KEY=<the key that was printed>
```

Create a sandbox, run a command, and destroy it:

```sh
curl -s -X POST http://localhost:8080/v1/sandboxes \
  -H "Authorization: Bearer $LSB_API_KEY" -H 'Content-Type: application/json' \
  -d '{"image":"python:3.12-slim","ttl_seconds":300}'
# {"id":"sbx_...","state":"running",...}

curl -s -X POST http://localhost:8080/v1/sandboxes/<sandbox-id>/executions \
  -H "Authorization: Bearer $LSB_API_KEY" -H 'Content-Type: application/json' \
  -d '{"cmd":["python","-c","print(6*7)"]}'
# {"exit_code":0,"stdout":"42\n","stderr":""}

curl -s -X DELETE http://localhost:8080/v1/sandboxes/<sandbox-id> \
  -H "Authorization: Bearer $LSB_API_KEY"
```

Commands are passed as an argv array and are not run through a shell.

The same steps with the `lsb` CLI, which reads the key from `LOOPSANDBOX_API_KEY` and the address
from `LOOPSANDBOX_URL` (default `http://localhost:8080`):

```sh
go build -o bin/lsb ./cmd/lsb
export LOOPSANDBOX_API_KEY=$LSB_API_KEY

id=$(./bin/lsb sandbox create --image python:3.12-slim --ttl 5m)
./bin/lsb sandbox exec "$id" -- python -c 'print(6*7)'   # prints 42, exits with the command's code
./bin/lsb sandbox connect "$id"                           # interactive terminal
./bin/lsb sandbox logs --follow "$id"                     # output of background processes
./bin/lsb sandbox kill "$id"
```

With the `container` driver a sandbox can only use an image from the built-in template catalog:
`busybox:latest`, `python:3.12-slim`, `node:20-slim`, `jupyter/scipy-notebook:latest` and
`browserless/chrome:latest`. `GET /v1/templates` returns the list.

The `firecracker` driver runs no image. A microVM boots the root filesystem in
`LOOPSANDBOX_FC_ROOTFS`, or the one of a template built with `sandboxctl template build`, so a
create that names an `image`, or a template that is an image, answers 400. Leave `image` out there.
`GET /v1/capabilities` tells the two apart before a create: `images.supported` is false on
`firecracker`, and on `container` `images.allowed` lists the catalog.

A command whose program cannot start is a result, not an error: exit code 127 when there is no such
program and 126 when it cannot be run, with the reason in the output.

The catalog also has templates whose images this repository builds, in `templates/Dockerfile`. Their
names are the ones of the e2b templates:

| Template | What it has |
|---|---|
| `base` | Debian with Node.js 24, Python 3, pip, git, curl, jq and ripgrep |
| `claude` | `base` with the Claude Code CLI, `claude` |
| `codex` | `base` with the OpenAI Codex CLI, `codex` |
| `gemini` | `base` with the Gemini CLI, `gemini` |
| `opencode` | `base` with the OpenCode CLI, `opencode` |
| `openclaw` | `base` with the OpenClaw CLI, `openclaw` |
| `droid` | `base` with the Factory CLI, `droid` |
| `amp` | `base` with the Amp CLI, `amp` |
| `desktop` | `base` with an Xfce desktop on a virtual display |

Each agent CLI is installed at an exact version and takes its credential from the environment of the
sandbox, for example from a secret. In `desktop`, `start-desktop` brings the display up; `scrot`
takes a screenshot and `xdotool` sends input. The screen cannot be watched live, because a sandbox
exposes no port.

The `templates` workflow builds each image, runs it with the restrictions of a sandbox, and on
`develop` publishes it as `ghcr.io/getloopscale/loopsandbox:template-<name>-<version>`. A published
tag is never overwritten: a change to `templates/` raises `TEMPLATES_VERSION` in the workflow and
`builtVersion` in `internal/templates/catalog.go`, and a test keeps the two equal.

## API

Every `/v1` route except the health checks requires `Authorization: Bearer <api key>`.

| Area | Routes |
| --- | --- |
| Sandboxes | `POST /v1/sandboxes`, `GET` and `DELETE /v1/sandboxes/{id}`, `GET /v1/sandboxes/{id}/metrics` |
| Commands | `POST /v1/sandboxes/{id}/executions`, `GET /v1/sandboxes/{id}/pty` (WebSocket) |
| Files | `GET /v1/sandboxes/{id}/files`, `PUT`, `GET` and `DELETE /v1/sandboxes/{id}/files/{path}`, `GET /v1/sandboxes/{id}/artifact-url/{path}`, `GET /v1/sandboxes/{id}/file-info/{path}`, `PUT /v1/sandboxes/{id}/directories/{path}`, `POST /v1/sandboxes/{id}/file-moves`, `POST /v1/sandboxes/{id}/watches`, `GET /v1/sandboxes/{id}/watches/{wid}/events`, `DELETE /v1/sandboxes/{id}/watches/{wid}`, `POST /v1/sandboxes/{id}/file-urls`, `GET` and `PUT /v1/signed-files/{token}` |
| Background processes | `POST` and `GET /v1/sandboxes/{id}/processes`, `GET /v1/sandboxes/{id}/processes/{pid}` and `/output`, `POST` and `DELETE /v1/sandboxes/{id}/processes/{pid}/stdin`, `POST /v1/sandboxes/{id}/processes/{pid}/signal`, `GET /v1/sandboxes/{id}/logs` |
| Code sessions | `POST /v1/sandboxes/{id}/sessions`, `POST /v1/sandboxes/{id}/sessions/{sid}/execute`, `DELETE /v1/sandboxes/{id}/sessions/{sid}` |
| Lifecycle | `POST /v1/sandboxes/{id}/fork`, `/pause`, `/resume` |
| Browser | `POST /v1/sandboxes/{id}/browser/navigate` and `/input`, `GET /v1/sandboxes/{id}/browser/screenshot` and `/dom` |
| Snapshots | `POST /v1/sandboxes/{id}/snapshots`, `GET /v1/snapshots`, `GET` and `DELETE /v1/snapshots/{snapid}`; start from one with `"snapshot"` in `POST /v1/sandboxes` |
| Secrets | `GET /v1/secrets`, `PUT` and `DELETE /v1/secrets/{name}` (scope `secrets:manage`); give them to a sandbox with `"secrets"` in `POST /v1/sandboxes` |
| Volumes | `POST` and `GET /v1/volumes`, `DELETE /v1/volumes/{vid}` |
| Templates | `GET` and `POST /v1/templates`, `GET /v1/templates/{id}` |
| Operations | `GET /v1/healthz`, `GET /v1/readyz`, `GET /metrics` (Prometheus) |

`api/openapi.yaml` describes every route. A test compares it with the route table in
`internal/api/router.go`, so the two cannot drift.

`POST /v1/sandboxes` accepts an `Idempotency-Key` header. `artifact-url` returns 501 unless an
artifact bucket is configured.

### MCP

The API serves an MCP endpoint at `/mcp/sandbox`, authenticated with the same API key. It exposes
49 tools that cover the REST API: sandboxes, commands, files, background processes, directory
watches, logs, metrics, code sessions, fork, pause, snapshots, volumes, templates, capabilities and
the browser. A tool is listed and callable only when the key has the scope that grants it.

Fourteen routes have no tool on purpose, among them the terminal WebSocket, the management of API
keys and of secrets, and signed file URLs. `internal/mcp/tools.go` lists each with its reason, and a test fails when a route
has neither a tool nor a reason.

## SDKs

Both SDKs are built from this repository.

TypeScript (`sdk/javascript`, Node 18 or newer). Build it with `make sdk`.

```ts
import { Sandbox } from 'loopsandbox';

// Reads LOOPSCALE_API_KEY, a key with the sandbox:execute scope from API Tokens in the console.
const sandbox = await Sandbox.create('python:3.12-slim', { timeoutMs: 300_000 });
await sandbox.files.write('hello.txt', 'hello\n');
const result = await sandbox.commands.run('cat hello.txt');
console.log(result.stdout);
await sandbox.kill();
```

`Sandbox` has the shape of the class of the same name in the e2b SDK, so a script written for e2b
runs after two changes: the import, and `LOOPSCALE_API_KEY` in place of `E2B_API_KEY`.
`LOOPSCALE_DOMAIN` names another console, and `LOOPSCALE_API_URL` a full base URL such as
`http://localhost:8080`.

| Area | Methods |
| --- | --- |
| `Sandbox` (static) | `create`, `connect`, `list`, `kill`, `getInfo`, `getMetrics`, `pause`, `setTimeout`, `updateNetwork` |
| `sandbox` | `kill`, `isRunning`, `getInfo`, `getMetrics`, `pause`, `setTimeout`, `updateNetwork`, `networkDenials` |
| `sandbox.commands` | `run` (with `background`, `cwd`, `envs`, `onStdout`, `onStderr`, `timeoutMs`), `connect`, `list`, `kill`, `sendStdin`, `closeStdin` |
| `sandbox.files` | `read` (`text`, `bytes`, `blob`), `write`, `writeFiles`, `list`, `exists`, `getInfo`, `makeDir`, `remove`, `rename` |
| `sandbox.pty` | `create`, `sendInput`, `resize`, `kill` |
| Errors | `SandboxError`, `AuthenticationError`, `InvalidArgumentError`, `NotFoundError`, `SandboxNotFoundError`, `FileNotFoundError`, `CommandExitError`, `RateLimitError`, `TimeoutError` |

What differs from e2b:

- Files live under `/workspace`, which is also where a command starts. A relative path resolves
  against it. In `sandbox.files` and in the `cwd` of a command, `/home/user`, the home of an e2b
  sandbox, stands for `/workspace`, so `files.write('/home/user/a.txt', ...)` writes
  `/workspace/a.txt`. Inside a sandbox of a template built here (`base`, the agent templates and
  `desktop`), `/home/user` is a link to `/workspace`, so a command line such as
  `cat /home/user/a.txt` works too. The other images have no such directory: there a command line
  has to say `/workspace` or use a relative path. Any other path outside the workspace, and any path with `..`, is refused with
  `InvalidArgumentError`.
- The SDK sends the API key only over HTTPS. An API URL with `http://` is refused with
  `InvalidArgumentError`, unless the host is `localhost`, `127.0.0.1` or `[::1]`.
- A create answers `RateLimitError` with the code `live_sandbox_limit` when the organization
  already holds as many live sandboxes as the deployment allows. A paused sandbox counts.
- A command line runs through `/bin/sh -c`, because not every image ships bash.
- The first argument of `Sandbox.create` is an image when it has a `:` or a `/`, and a template
  otherwise: the name of a built-in one (`Sandbox.create('python')`), or the name or id of one you
  registered.
- `getMetrics` answers one sample, the current one, with `memUsed`, `memTotal`, `cpuUsageNs`, `diskUsed`
  and `diskTotal`. The disk figures are absent for a paused sandbox.
- `Sandbox.connect` resumes a paused sandbox. A terminal pid names a terminal opened by the same
  `sandbox.pty` object.
- `sandbox.networkDenials()` lists the outbound connections the sandbox was refused. e2b has no
  equivalent.

What the e2b SDK has and this one does not: `getHost`, `uploadUrl`, `downloadUrl`, `getMcpUrl`,
`getMcpToken`, `git`, `files.watchDir`, `commands.streamInput`, `read` with `format: 'stream'`,
`Sandbox.fork`, and the snapshot methods on `Sandbox`.

The client underneath is still exported. `new LoopSandbox({ baseUrl, apiKey })` reaches every route
of the API, including watches, code sessions, snapshots, volumes, templates and signed file URLs.

Python (`sdk/python`, Python 3.9 or newer, no runtime dependencies). Install it with
`pip install ./sdk/python`.

```python
from loopsandbox import Sandbox

# Reads LOOPSCALE_API_KEY, like the TypeScript SDK.
sandbox = Sandbox.create("python:3.12-slim", timeout=300)
sandbox.files.write("hello.txt", "hello\n")
result = sandbox.commands.run("cat hello.txt")
print(result.stdout)
sandbox.kill()
```

The Python `Sandbox` follows the Python SDK of e2b: `create`, `connect`, `list`, `kill`, `is_running`,
`get_info`, `get_metrics`, `pause`, `set_timeout`, `update_network` and `network_denials`, with
`kill` and the methods after it callable on the class with a sandbox id or on the object.
`sandbox.commands` has `run`, `connect`, `list`, `kill`, `send_stdin` and `close_stdin`, and
`sandbox.files` has `read`, `write`, `write_files`, `list`, `exists`, `get_info`, `make_dir`,
`remove` and `rename`. Timeouts are in seconds. The exceptions carry the e2b names:
`SandboxException`, `AuthenticationException`, `InvalidArgumentException`, `NotFoundException`,
`SandboxNotFoundException`, `FileNotFoundException`, `CommandExitException`, `TimeoutException`
and `RateLimitException`. The differences and absences listed for TypeScript apply, and the Python
SDK has no `sandbox.pty`, because it has no dependency that speaks WebSocket.

The client underneath is `LoopSandbox(api_key, base_url)`. It also has `run_code` for stateful code
sessions, `fork`, and adapters in `loopsandbox.adapters` that expose a sandbox as OpenAI or
LangChain tools.

## Configuration

The API and the worker read their configuration from environment variables.

| Variable | Default | Meaning |
| --- | --- | --- |
| `DATABASE_URL` | `postgres://postgres:postgres@localhost:5432/loopsandbox?sslmode=disable` | PostgreSQL connection string. |
| `LOOPSANDBOX_ADDR` | `:8080` | API listen address. |
| `LOOPSANDBOX_DRIVER` | none, required | Runtime driver: `container` or `firecracker`. |
| `LOOPSANDBOX_AUTH` | `standalone` | `standalone` authenticates API keys. `loopscale` verifies a signed edge forward plus a JWT and needs the `LOOPSANDBOX_LOOPSCALE_*` variables. `gateway` trusts a gateway that authenticated the caller: see the two rows below. |
| `LOOPSANDBOX_GATEWAY_PUBKEYS` | none | With `LOOPSANDBOX_AUTH=gateway`: comma-separated base64 Ed25519 public keys of the gateway. The sandbox accepts the tenant and the user of a request one of them signed, with the headers `X-Loop-Runtime-{User-ID,Tenant,Timestamp,Nonce,Signature}`. Whoever holds the private key acts as any tenant, so expose the API only to the gateway. |
| `LOOPSANDBOX_GATEWAY_TENANT_PLAN` | `starter` | With `LOOPSANDBOX_AUTH=gateway`: plan of a tenant created on its first request. A tenant that exists keeps its plan. |
| `LOOPSANDBOX_QUEUE` | `pg` | Worker job queue: `pg` (PostgreSQL) or `nats` (NATS JetStream, with `LOOPSANDBOX_NATS_URL`). |
| `LOOPSANDBOX_RECONCILE_INTERVAL` | `10s` | How often the worker looks for expired sandboxes. |
| `LOOPSANDBOX_EMBEDDED_WORKER` | unset | `true` runs the worker loops inside the API process. Always on with the `firecracker` driver. |
| `LOOPSANDBOX_SANDBOX_IMAGE` | `busybox:latest` | Image used by the `container` driver when a request names none. |
| `LOOPSANDBOX_USAGE_WEBHOOK_URL` | unset | Where the worker posts usage events, in batches, as `{"events":[{"event_id","tenant_id","metric","amount","period"}]}`. Unset, they are written to the log. A batch is sent again until the receiver answers 2xx, so the receiver must ignore an `event_id` it has seen. |
| `LOOPSANDBOX_USAGE_WEBHOOK_SECRET` | unset | When set, each usage request carries `X-LoopSandbox-Signature: sha256=<hex HMAC-SHA256 of the body>`. |
| `LOOPSANDBOX_RATE_LIMIT_RPS` | `100` | Requests per second each API key may make, on average. Beyond it the API answers 429 with `Retry-After`. `0` turns the limit off. Each API replica counts on its own. |
| `LOOPSANDBOX_RATE_LIMIT_BURST` | twice the rate | Requests an API key may make at once. |
| `LOOPSANDBOX_MAX_LIVE_SANDBOXES_PER_TENANT` | `20` | Sandboxes one tenant may hold at once, counting the pending, the running and the paused ones. A paused sandbox on the `container` driver keeps its memory on the host, so it holds its place. Beyond the limit a create answers 429 with the code `live_sandbox_limit`. `0` removes the limit. Each API replica counts on its own, so creates in flight on several replicas can pass it. |
| `LOOPSANDBOX_MAX_SANDBOX_CPU_COUNT`, `LOOPSANDBOX_MAX_SANDBOX_MEMORY_MB` | `8`, `8192` | The most vCPUs and MiB of memory one sandbox may ask for with `cpu_count` and `memory_mb`. A create beyond them answers 400. A sandbox that asks for nothing gets the driver's default: 1 vCPU and 512 MiB on `container`, 1 vCPU and 256 MiB on `firecracker`. |
| `LOOPSANDBOX_SECRETS_KEY` | unset | 64 hexadecimal characters (`openssl rand -hex 32`): the key that encrypts tenant secrets at rest. Unset, the `/v1/secrets` routes answer 501. Every replica needs the same value, and losing it loses the secrets. |
| `LOOPSANDBOX_URL_SIGNING_KEY` | unset | Secret of at least 32 bytes that signs file URLs. Unset, `POST /v1/sandboxes/{id}/file-urls` answers 501. Every replica needs the same value. |
| `LOOPSANDBOX_PUBLIC_URL` | unset | Address clients reach the API at, used in signed file URLs. Unset, the URL is built from the request. |
| `LOOPSANDBOX_AGENT_BIN` | unset; `/lsb-agent` in the published image | Path of a static `lsb-agent` binary. With it, the `container` driver runs the agent as the first process of every sandbox, which enables background processes, directory watches, code sessions and the interactive terminal, and reaps orphaned processes. |
| `LOOPSANDBOX_CONTAINER_NETWORK` | unset | `on`, or a comma-separated list of IPv4 DNS resolvers (the default is `8.8.8.8`). With it, the `container` driver gives every sandbox a network and a second container that enforces its outbound rules. Needs `LOOPSANDBOX_AGENT_BIN`. Unset, a sandbox has no network at all. |
| `LOOPSANDBOX_FC_BIN`, `LOOPSANDBOX_FC_KERNEL`, `LOOPSANDBOX_FC_ROOTFS`, `LOOPSANDBOX_FC_STATEDIR` | none | Firecracker binary, guest kernel, root filesystem and state directory. |
| `LOOPSANDBOX_FC_SNAPSHOT_KEY` | a random key per process | 64 hexadecimal characters (`openssl rand -hex 32`). Seals the guest memory of paused sandboxes and named snapshots on disk. With the random key, a named snapshot cannot be restored after the API restarts. |
| `LOOPSANDBOX_FC_SNAPSHOT_BUCKET` | unset | S3 bucket for the sealed files of paused sandboxes and named snapshots. Set, a paused sandbox keeps no files on the node, and a snapshot the node no longer has is fetched back on restore. Credentials and region come from the AWS SDK default chain (on EKS, the pod's role through IRSA or Pod Identity, and `AWS_REGION`); no access key is read. Related: `LOOPSANDBOX_FC_SNAPSHOT_PREFIX` (key prefix) and `LOOPSANDBOX_FC_SNAPSHOT_ENDPOINT` (an S3 compatible server other than AWS). |
| `LOOPSANDBOX_FC_JAILER` | unset | Path of the Firecracker `jailer` binary. Set, every microVM runs chrooted to its own directory as a uid of its own, never the API's; the API must run as root. Unset, the VMs run as the API's user, and the driver refuses to start as root. |
| `LOOPSANDBOX_FC_JAILER_UID_BASE`, `LOOPSANDBOX_FC_JAILER_UID_COUNT` | `900000`, `10000` | The range of uids the jailer gives the VMs, one per VM alive. The count is the most VMs at once. |
| `LOOPSANDBOX_FC_NETWORK` | unset | `on`, or a comma-separated list of IPv4 DNS resolvers (the default is `8.8.8.8`). Needs `LOOPSANDBOX_FC_JAILER`. With it, every microVM gets a network interface in a network namespace of its own, and its outbound traffic goes through a proxy in the API that applies the sandbox's `allow_out` and `deny_out` rules and never reaches the metadata service, private, loopback or link-local addresses. Unset, a sandbox has no network at all. |
| `LOOPSANDBOX_FC_WARMPOOL` | `0` | Number of pre-booted microVMs kept ready for snapshot restore. |
| `LOOPSANDBOX_ARTIFACT_BUCKET` | none | S3 bucket for artifact URLs. Related: `LOOPSANDBOX_ARTIFACT_REGION`, `_ENDPOINT`, `_ACCESS_KEY`, `_SECRET_KEY`. |
| `LOOPSANDBOX_WEBHOOK_URL` | none | When set, sandbox created, exec and destroyed events are POSTed to this URL. |
| `LOOPSANDBOX_TRIVY_BIN` | none | Path to the `trivy` binary that scans public templates before they are published. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | none | When set, the API and the worker export traces to this OTLP/HTTP collector. The other standard `OTEL_*` variables apply. |
| `LOOPSANDBOX_CELLS` | `cell-0` | Comma-separated list of cells that tenants are routed to. |

## Development

```sh
make test              # unit and end-to-end tests, with and without -tags fakedriver, no Docker needed
make test-integration  # integration tests against a real PostgreSQL (needs Docker)
make conformance       # black-box conformance suite against a driver (DRIVER=container|firecracker)
make load-test         # latency checks under concurrency; run on a quiet machine
make ci                # vet, golangci-lint, tests and helm lint
make sdk-test          # TypeScript SDK unit tests
make sdk-e2e           # boots PostgreSQL and the API, then drives them through the TypeScript SDK
make fc-assets         # fetch Firecracker, a guest kernel and build the lsb-agent rootfs
make fc-test           # Firecracker driver tests against real microVMs (needs /dev/kvm)
make dev               # k3d cluster with PostgreSQL and the API installed through the Helm chart
```

Dependencies are vendored in `vendor/`. The build also works without that directory:
`go build -mod=mod ./...` fetches the modules listed in `go.mod`, all of them public.

## Deployment

- `Dockerfile` builds one image that contains the `api`, `worker`, `sandboxctl` and `lsb` binaries.
- `deployments/compose/self-host.yml` brings up the API and PostgreSQL on one machine, with the
  `container` driver. [docs/guides/self-host.md](docs/guides/self-host.md) goes from an empty
  machine to a command running in a sandbox. `control-plane-ha.yml` and `pg-ha.yml` are short-lived topologies used by
  `scripts/validate-cp-ha.sh` and `scripts/validate-pg-ha.sh` to test API and PostgreSQL failover.
  They are not production deployments.
- `deployments/kubernetes/loopsandbox` is a Helm chart for the API, the worker, PostgreSQL and NATS.
  It runs the `container` driver, or with `driver: firecracker` a single API replica that runs
  the worker loops itself, pinned by `firecracker.nodeSelector` to a dedicated node group with
  KVM and tolerating its taint. That mode needs the Firecracker assets on the node
  (`firecracker.assetsHostPath`) and a Secret with the snapshot key
  (`firecracker.snapshotKey.existingSecret`); the render fails while either, or the node
  selector, is missing. Its pod is privileged for the jailer, takes `/dev/kvm` from the node or
  from a device plugin (`firecracker.kvmResource`), keeps its state on a PersistentVolumeClaim
  and does not use Docker. `firecracker.snapshotStore.bucket` keeps paused sandboxes and snapshots in S3,
  reached with the role of the service account in `serviceAccount` (IRSA or EKS Pod Identity), with
  no access key. It ships no database password: set `postgres.password`
  or `postgres.existingSecret`, or turn the bundled PostgreSQL off and name the Secret that holds
  your own connection string in `externalDatabase.existingSecret`. The bundled PostgreSQL accepts
  network connections over TLS only.
- `deployments/terraform/eks-metal` is a Terraform reference for an EKS node group on bare metal.
  It has been checked with `terraform validate` and has not been applied to a real account.

The `supply-chain` workflow builds the image on pushes to `develop` and on `v*` tags, pushes it to
GHCR, scans it with trivy, generates an SBOM and signs the image with cosign.

## Community

- [CONTRIBUTING.md](CONTRIBUTING.md) explains how to send a change.
- [ROADMAP.md](ROADMAP.md) lists what is planned.
- [GOVERNANCE.md](GOVERNANCE.md) and [MAINTAINERS.md](MAINTAINERS.md) describe who decides and how.
- [SECURITY.md](SECURITY.md) explains how to report a vulnerability.
- [ADOPTERS.md](ADOPTERS.md) lists who uses the project.

Everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## License

Proprietary. All rights reserved. See [LICENSE](./LICENSE). The TypeScript and Python SDKs in
`sdk/javascript` and `sdk/python` are licensed under the MIT License.
