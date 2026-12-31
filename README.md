# LLM Router

Use one OpenAI-compatible API for your own model servers, or run a hub
to **share local models with friends**.

## Share models with friends

You run a coding model. A friend runs a vision model. With **hub mode**,
you can both use either model without loading it on both machines.
One person hosts the hub. The hub itself needs no GPU.

```mermaid
flowchart LR
    Hub["Shared hub behind HAProxy"]
    You["Your PC · coding model"] -->|Outbound gRPC over TLS| Hub
    Friend["Friend's PC · vision model"] -->|Outbound gRPC over TLS| Hub
    Hub <-->|HTTPS + user key| Apps["Your group's chat apps and IDEs"]
```

Each contributor chooses which models to share and how many requests to
run at once. The hub sends work back over the connections shown above.
**Contributors need no inbound ports or port forwarding.**

Already use LLM Router? [Import hub models](docs/federation.md#import-hub-models)
and keep your clients' API address. Select `hub/vision` to use a friend's
`vision` model. Local requests never fall back to the hub.

**Share with people you trust.** The hub operator and the contributor
who runs your request can read the prompt and response.

[Set up a hub](docs/federation.md#set-up-the-hub) ·
[Join with the CLI or Docker](docs/federation.md#one-line-onboarding)

## Route local requests

No hub is required. The router reads each server's model list and sends
requests to the matching server.

- Works with vLLM, TensorFold and LM Studio.
- Keeps model names and request bodies unchanged by default. Optional [auto routing](#auto-routing) and [model prefixes](#model-prefixes) change only the `model` field; optional [prefix cache helpers](#prefix-cache-helpers) sort tool schemas.
- Supports streaming, chat completions, completions, responses and embeddings.
- Accepts [Anthropic Messages](docs/messages.md) and converts them to chat completions, including streaming and custom tools.
- Rejects duplicate model IDs instead of choosing a server. A [model prefix](#model-prefixes) keeps the IDs of two servers apart.
- Returns OpenAI errors on OpenAI routes and Anthropic errors on Messages routes.

## Install

Each release has packages for `amd64` and `arm64`.

### Debian and Ubuntu with APT

```sh
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://awlx.github.io/llm-router/llm-router.gpg.key \
  | sudo gpg --dearmor -o /etc/apt/keyrings/llm-router.gpg
echo "deb [signed-by=/etc/apt/keyrings/llm-router.gpg] https://awlx.github.io/llm-router stable main" \
  | sudo tee /etc/apt/sources.list.d/llm-router.list
sudo apt update
sudo apt install llm-router
```

The package installs these files:

- `/usr/bin/llm-router`: the binary.
- `/etc/llm-router/config.json`: the configuration. Only `root` and the
  `llm-router` group can read it. Upgrades keep your changes.
- `/etc/default/llm-router` (optional): environment variables for the
  service, for example API keys for `api_key_env`. Create it with mode `0600`.
- `/lib/systemd/system/llm-router.service`: a hardened systemd unit. The
  service runs as the `llm-router` system user.

The package enables the service, but does not start it. Edit the
configuration first, then start the service:

```sh
sudoedit /etc/llm-router/config.json
sudo systemctl start llm-router
```

Upgrades restart the service if it runs. To install a downloaded release
file, run `sudo apt install ./llm-router_<version>_<arch>.deb`.

### Docker

Images for `linux/amd64` and `linux/arm64` are on
`ghcr.io/awlx/llm-router`. The image runs as a non-root user.

In the container, the router must listen on all interfaces. Copy
`config.example.json` to `config.json`, set `"listen": "0.0.0.0:1234"`, and
set your server addresses. Then run:

```sh
docker run -d --name llm-router --restart unless-stopped \
  -p 127.0.0.1:1234:1234 \
  -v "$PWD/config.json:/etc/llm-router/config.json:ro" \
  ghcr.io/awlx/llm-router:latest
```

### Binary

Download `llm-router_<version>_linux_<arch>.tar.gz` from the
[releases](https://github.com/awlx/llm-router/releases). Use `SHA256SUMS`
to verify the file.

### Build from source

You need Go 1.23 or newer.

```sh
git clone https://github.com/awlx/llm-router.git
cd llm-router
go build -trimpath -o llm-router ./cmd/llm-router
```

To set the version that `llm-router -version` shows:

```sh
go build -trimpath \
  -ldflags="-s -w -X github.com/awlx/llm-router/internal/version.Version=v1.2.3" \
  -o llm-router ./cmd/llm-router
```

### Project layout

| Path | Contents |
| --- | --- |
| `cmd/llm-router` | Command: flags, wiring, signal handling. |
| `internal/config` | Load and validate the JSON configuration. |
| `internal/router` | Model discovery, request routing, proxy, CORS, client authentication, metrics, access log. |
| `internal/server` | HTTP server with graceful shutdown, listen address checks. |
| `internal/version` | Build version, set with `-ldflags`. |

## Configure

```sh
cp config.example.json config.json
```

Edit `config.json`. Replace the example addresses with your server addresses,
such as `http://127.0.0.1:8000`. The router removes a trailing `/v1`.

```sh
./llm-router -config ./config.json
```

You can also set the config path in `LLM_ROUTER_CONFIG`. The `-config` flag
has priority.

Set your client's base URL to `http://127.0.0.1:1234/v1`.
Use a model ID from `GET /v1/models`.
`GET /v1/models/{id}` returns one model.

Run `llm-router -version` to show the installed version.

### Configuration keys

| Key | Default | Description |
| --- | --- | --- |
| `listen` | `127.0.0.1:1234` | Address and port for the router. |
| `hub` | off | Run a central hub behind HAProxy. Only named user keys and approved online sponsors can request inference. |
| `contributor` | off | Share local models with a [pinned hub](docs/federation.md#connect-a-contributor). |
| `discovery_interval_seconds` | `15` | Time between model list updates. |
| `discovery_timeout_seconds` | `4` | Time limit for one model list request. |
| `discovery_grace_seconds` | `60` | Time to keep the models of a server after its model list fails. Set `0` to remove the models at once. |
| `max_request_bytes` | `33554432` | Maximum request body size. |
| `shutdown_timeout_seconds` | `30` | Time limit for open requests and streams after `SIGTERM` or `SIGINT`. |
| `response_header_timeout_seconds` | `600` | Time limit for the response headers of a server. Streams after the headers have no time limit. |
| `max_idle_conns_per_host` | `32` | Maximum idle keep-alive HTTP connections per upstream server. |
| `canonicalize_tools` | `false` | Sort `tools` (and legacy `functions`) entries and their JSON object keys to prevent prefix-cache misses. |
| `prefix_cache_diagnostics` | `false` | Track per-conversation prefix hash drift in metrics and logs without storing prompts. |
| `endpoints[].name` | | Unique server name. Metrics and logs use this name. |
| `endpoints[].parallelism` | `0` | Concurrent requests the backend can serve across its model IDs. Used for [contributor capacity](docs/federation.md#share-spare-capacity). `0` means unknown. |
| `endpoints[].url` | | Server address. The router removes a trailing `/v1`. |
| `endpoints[].api_key` | | API key for a server that needs authentication, for example vLLM with `--api-key`. |
| `endpoints[].api_key_env` | | Name of an environment variable that contains the API key. Use this or `api_key`, not both. |
| `endpoints[].model_prefix` | | Text added to the front of every model ID of this server, for example `friend/`. See [Model prefixes](#model-prefixes). |
| `client_api_key` | | Admin API key for clients. Clients send `Authorization: Bearer <key>`. The environment variable `LLM_ROUTER_API_KEY` has priority. |
| `guests_file` | | Path to a read-only JSON file of named guest API keys and limits. See [Guest API keys](#guest-api-keys). |
| `guests_max_in_flight` | `0` | Shared concurrent inference limit across all guest keys. `0` disables the shared cap. Requires `guests_file`. |
| `auth_trusted_cidrs` | | Client IP addresses or CIDR ranges allowed without an API key when `client_api_key` or `guests_file` is set. Uses the client IP resolved through `trusted_proxies`. |
| `auth_exempt_paths` | | Paths that do not need an API key. Allowed values: `/metrics`, `/health`, `/ready`. |
| `trusted_proxies` | `["127.0.0.0/8", "::1/128"]` | Proxy addresses or CIDR ranges that can set the client IP with `X-Forwarded-For`. Set `[]` to ignore the header. |
| `model_metadata` | | Extra fields for model entries in `GET /v1/models`. |
| `cors_allowed_origins` | | Browser origins for CORS. See [Browser clients](#browser-clients). |
| `auto_routing` | | Enables the model `auto`. See [Auto routing](#auto-routing). |

If a server has an API key, the router sends `Authorization: Bearer <key>`
to that server. This replaces the `Authorization` header of the client for
that server only. For other servers, the router sends the client header unchanged.

## Model prefixes

Two servers can list the same model ID, for example your own server and a
friend's router. The router rejects a duplicate ID. To keep both, give one
server a prefix:

```json
{"name": "friend", "url": "https://router.example.org", "api_key_env": "FRIEND_KEY", "model_prefix": "friend/"}
```

- `GET /v1/models` lists the friend's `glm` as `friend/glm`. Your own `glm`
  keeps its name.
- Clients select `friend/glm`. The router removes the prefix from the
  `model` field and sends `glm` to that server. It changes nothing else in
  the request. Requests to servers without a prefix are forwarded unchanged.
- Responses come back unchanged, so their `model` field shows `glm`.
- Use the prefixed ID everywhere else in the configuration: guest
  `allowed_models`, `model_metadata`, `auto_routing` candidates and
  selector, and a contributor's `offer_models`.
- The prefix has 1 to 64 printable characters without spaces. Do not use a
  contributor's `import_prefix`, which is reserved for hub models.

## Auto routing

Auto routing is off by default. With `auto_routing`, clients can send
`model: "auto"`. The router selects one model and server for the conversation
so the server can reuse its prompt cache. Requests that name a model bypass
selection.

Example `config.json`. Replace the URLs and model IDs with your own.

```json
{
  "listen": "127.0.0.1:1234",
  "endpoints": [
    {"name": "node-a", "url": "http://192.0.2.10:8000"},
    {"name": "node-b", "url": "http://192.0.2.11:8000"}
  ],
  "auto_routing": {
    "selector_model": "small-model",
    "fallback_model": "strong-model",
    "compaction_model": "fast-model",
    "candidates": {
      "fast-model": "Summaries, extraction and routine code edits with a clear result.",
      "strong-model": "Unclear problems, changes across components and tasks with trade-offs."
    }
  }
}
```

| Key | Default | Description |
| --- | --- | --- |
| `selector_model` | | Discovered model ID that selects a candidate. It must support non-streaming chat completions. |
| `selector_timeout_ms` | `1000` | Time limit for the selector call. |
| `fallback_model` | | Candidate to use if the selector fails. Empty: the request fails. |
| `compaction_model` | | Optional candidate for unpinned standalone conversation-compaction requests. Empty: use normal selection. |
| `candidates` | | Model IDs and a short description of the tasks for each model. |

The router reads the capabilities of each candidate from its entry in
`GET /v1/models`. Set missing values with `model_metadata`:

| Field | Capability |
| --- | --- |
| `architecture.input_modalities` contains `image` | Image input |
| `supported_parameters` contains `tools` | Tool calls |
| `supported_parameters` contains `response_format` or `structured_outputs` | Structured output |
| `context_length` or `max_model_len` | Context window size |

If image, tool or structured output support is not listed, the router treats it
as unsupported. If the context window size is known, an explicit output token
limit must be smaller than it. The router does not count prompt tokens or
check that the prompt and output fit together.

Clients:

- Send `model: "auto"` to `POST /v1/chat/completions` or `POST /v1/responses`.
- If the client supports custom headers, send `X-LLM-Conversation-ID` with a
  random UUID and reuse it with the same `Authorization` header for every turn.
  If the header is absent, the router matches the conversation using hashes of
  its non-system messages. It does not retain those messages.
- Read the selected model from the response header `X-LLM-Selected-Model`.

Responses requests keep their original format. The selected server must support
`/v1/responses`; the router does not translate protocols. Auto routing supports
text, images, function tools and `text.format` structured output. Other input
and tool types return `400`.

For Responses clients without custom headers, send the full `input` history on
each turn. Requests with `previous_response_id` or `conversation` need
`X-LLM-Conversation-ID` and an existing pin. If the pin is missing, the router
returns `409` rather than selecting another model for server-side history.

Selection:

1. The router removes candidates that are not available or do not have a
   necessary capability. If one candidate stays, the router uses it.
2. The router sends the descriptions and up to 4 KiB of user text to the
   selector. Use a selector server you trust with this text. The router does
   not send images or client credentials to the selector.
3. If the selector fails, the router uses `fallback_model` if it is eligible.

The router does not change the model of a conversation. If the server of the
model is not available, the router returns `503`. If a later turn needs a
capability that the model does not have, the router returns `409`. If message
history matches more than one conversation, it returns `409` rather than
choosing a model that could switch the conversation. Start a new chat or use
the conversation header to disambiguate. Start a new conversation ID to select
again. The router keeps up to 10,000 conversations in memory and forgets them
at restart.

If a server sends a model with the ID `auto`, auto routing returns `409`.

## Prefix cache helpers

Both options are off by default and apply to `POST /v1/chat/completions` and
`POST /v1/responses`.

- `canonicalize_tools: true` sorts `tools` (and legacy `functions` on chat
  completions) by type and name, and sorts JSON object keys inside each tool
  definition. It leaves messages and other fields unchanged and preserves
  numeric literals and unescaped `<`, `>`, and `&` characters.
- `prefix_cache_diagnostics: true` keeps SHA-256 hashes of the latest 4,096
  conversations in memory (no prompt text) and classifies each turn as `new`,
  `hit`, `miss_system_changed`, `miss_tools_changed`, or
  `miss_history_rewritten` in Prometheus metrics and the request log.

## Client authentication

On a standalone router or contributor, set `LLM_ROUTER_API_KEY`, `client_api_key`, or `guests_file` to require authentication.
In hub mode, the shared key is for local monitoring only. Guest keys cannot use the hub.
Requests without valid credentials get `401` with the error code `invalid_api_key`.

- The router does not send `client_api_key` or guest API keys to model servers.
- To let Prometheus or a liveness probe connect without a key, add the path
  to `auth_exempt_paths`, for example `["/metrics", "/health"]`.
- To let trusted local networks connect without a key while external clients need
  a key, set `auth_trusted_cidrs`, for example `["192.0.2.0/24"]`. Behind a reverse
  proxy, configure the proxy to overwrite `X-Forwarded-For` and do not include the
  proxy IP in `auth_trusted_cidrs` unless direct requests from that proxy are trusted.
- CORS preflight requests (`OPTIONS`) from an origin in `cors_allowed_origins` do not need a key.

## Guest API keys

Use `guests_file` to give external users individual revocable API keys with model
allowlists and request limits. The router process only reads `guests_file` and never
writes to `config.json` or `guests_file`.

Manage `guests_file` with the CLI. Plaintext keys are printed once by the CLI and
stored only as salted SHA-256 hashes:

```sh
# Create a guest and print its one-time API key
llm-router guests add -file /etc/llm-router/guests.json \
  -name alice -models fast-model,auto -max-in-flight 1 -rpm 20 -max-request-bytes 4194304

# List configured guests (never prints keys or hashes)
llm-router guests list -file /etc/llm-router/guests.json

# Change limits, rotate a key, disable/enable, or remove a guest
llm-router guests update -file /etc/llm-router/guests.json -name alice -models fast-model -rpm 10
llm-router guests rotate -file /etc/llm-router/guests.json -name alice
llm-router guests disable -file /etc/llm-router/guests.json -name alice
llm-router guests enable -file /etc/llm-router/guests.json -name alice
llm-router guests remove -file /etc/llm-router/guests.json -name alice
```

You can pass `-config /etc/llm-router/config.json` (or `LLM_ROUTER_CONFIG`) instead of
`-file` to use `guests_file` from the router config.

Send `SIGHUP` (or run `sudo systemctl reload llm-router`) to reload `guests_file`
without closing open streams. If the file is invalid, the router logs the error
and keeps the previous guest table.

When using the Debian package or systemd unit (`User=llm-router`, `Group=llm-router`),
set group read permission on `guests.json` after creating it:

```sh
sudo chgrp llm-router /etc/llm-router/guests.json
sudo chmod 0640 /etc/llm-router/guests.json
```

Later CLI updates preserve non-world-readable permissions and file ownership.

Guest rules:

- Guest keys cannot access `/health`, `/ready`, or `/metrics` (`403 forbidden`),
  unless a path is listed in `auth_exempt_paths`.
- `allowed_models` must list specific model IDs or `["*"]`. `GET /v1/models`
  shows only allowed models. Requests for other models get `403 model_not_allowed`
  before upstream lookup.
- With `auto_routing`, add `"auto"` to `allowed_models` to let a guest use
  `model: "auto"`. Auto routing selects only from candidates in the guest's
  `allowed_models`.
- `max_in_flight` caps concurrent inference requests per guest; `guests_max_in_flight`
  in `config.json` caps concurrent inference requests across all guests (`429 concurrency_limit_exceeded`).
  Trusted CIDRs and `client_api_key` are not subject to guest limits.
- `requests_per_minute` limits requests per guest in a sliding 60-second window
  (`429 rate_limit_exceeded` with `Retry-After`).
- `max_request_bytes` applies a stricter per-guest request body limit when smaller
  than the router's `max_request_bytes`.
- Disabled guest keys are rejected with `401` even from `auth_trusted_cidrs`.
  Valid guest keys sent from `auth_trusted_cidrs` still enforce that guest's limits.

## Server failures

If the model list of a server fails, the router keeps the last known models of
that server for `discovery_grace_seconds`. During this time:

- Requests for these models get `503` with the error code `model_unavailable`
  and a `Retry-After` header.
- `GET /v1/models` continues to show these models.
- A model ID that is also on a different server continues to be a duplicate.
- `/health` shows these models in `unavailable_models`.

When the server is available again, the router sends requests to it again.
After the grace period, the router removes the models, and requests get `404`.

## Shutdown

On `SIGTERM` or `SIGINT`, the router stops new connections. Open requests and
streams continue until they finish or `shutdown_timeout_seconds` ends. Then
the router closes the remaining connections. Set the stop timeout of your
service manager to a longer time, for example `TimeoutStopSec` in systemd.

In a container, set `listen` to `0.0.0.0:<port>`. If `listen` is a loopback
address in a container, the router logs a warning.

## Docker demo

Try the router with two mock servers. No GPU or model download is needed.

```sh
docker compose -f docker-compose.test.yml up --build -d
# Wait a few seconds for model discovery.
curl -q -fsS http://127.0.0.1:18235/v1/models
docker compose -f docker-compose.test.yml down
```

For HTTPS, use the [Traefik example with Let's Encrypt and Hetzner DNS](examples/traefik).

## Browser clients

CORS is off by default. To let a web app call the router from a browser, set
`cors_allowed_origins` in the configuration or `LLM_ROUTER_CORS_ORIGINS`:

```sh
LLM_ROUTER_CORS_ORIGINS=https://app.example.com,http://localhost:3000
```

Use `*` to allow all origins. The environment variable replaces the
configuration value. When CORS is on, the router removes CORS headers from
server responses and sends its own headers.

## Limits and access

- No load balancing, failover or audio routes.
- No built-in TLS. Keep the router on loopback, or put a TLS proxy in front of it.
- Client authentication is optional outside hub mode. Without it, all clients can use all routes.
- Logs include client IPs and model IDs. The router reads the client IP from
  `X-Forwarded-For` only if the request comes from an address in `trusted_proxies`. Health errors can include server addresses.

## Monitoring

Use `/health` for discovery status and `/metrics` for Prometheus metrics.
`/health` always returns 200 while the process runs. Use it as a liveness check.
`/ready` returns 503 when no model is routable. Use it as a readiness check.
Metrics cover requests, errors, active streams, duration and body sizes.
For jobs received from a hub, use the [contributor metrics](docs/federation.md#monitor-a-contributor)
and the **Contributor** row in the router dashboard.
`llm_router_time_to_first_byte_seconds` measures the time from request start
to the first body byte sent to the client. For streams, it is close to the
time to first token. The router records it only for status codes below 400.

The router writes one log line when each API request ends. The line has the
client IP, model, server name, status, outcome, duration and body sizes.

### Metrics

| Metric | Type | Labels |
| --- | --- | --- |
| `llm_router_requests_total` | Counter | `endpoint`, `model`, `route`, `code`, `outcome` |
| `llm_router_request_duration_seconds` | Histogram | `endpoint`, `model`, `route` |
| `llm_router_response_headers_duration_seconds` | Histogram | `endpoint`, `model`, `route` |
| `llm_router_time_to_first_byte_seconds` | Histogram | `endpoint`, `model` |
| `llm_router_request_bytes_total` | Counter | `endpoint`, `model`, `route` |
| `llm_router_response_bytes_total` | Counter | `endpoint`, `model`, `route` |
| `llm_router_request_size_bytes` | Histogram | `endpoint`, `model`, `route` |
| `llm_router_response_size_bytes` | Histogram | `endpoint`, `model`, `route` |
| `llm_router_requests_in_flight` | Gauge | `endpoint`, `model` |
| `llm_router_discovery_requests_total` | Counter | `endpoint`, `result` |
| `llm_router_discovery_duration_seconds` | Histogram | `endpoint` |
| `llm_router_endpoint_up` | Gauge | `endpoint` |
| `llm_router_model_info` | Gauge | `endpoint`, `model` |
| `llm_router_models` | Gauge | none |
| `llm_router_model_conflicts` | Gauge | none |
| `llm_router_discovery_last_update_timestamp_seconds` | Gauge | none |
| `llm_router_auto_routing_duration_seconds` | Histogram | `result` |
| `llm_router_tools_canonicalized_total` | Counter | `endpoint`, `model`, `changed` |
| `llm_router_prefix_cache_events_total` | Counter | `endpoint`, `model`, `status` |
| `llm_router_guest_requests_total` | Counter | `guest`, `model`, `code`, `outcome` |
| `llm_router_guest_requests_in_flight` | Gauge | `guest` |
| `llm_router_guests` | Gauge | none |
| `llm_router_contributor_connected` | Gauge | none |
| `llm_router_contributor_slots` | Gauge | none |
| `llm_router_contributor_model_slots` | Gauge | `endpoint`, `model` |
| `llm_router_federation_model_slots` | Gauge | `contributor`, `model` |
| `llm_router_federation_model_in_flight` | Gauge | `contributor`, `model` |
| `llm_router_contributor_in_flight` | Gauge | `endpoint`, `model` |
| `llm_router_contributor_requests_total` | Counter | `endpoint`, `model`, `route`, `code`, `outcome` |
| `llm_router_contributor_request_duration_seconds` | Histogram | `endpoint`, `model`, `route` |
| `llm_router_contributor_time_to_first_byte_seconds` | Histogram | `endpoint`, `model`, `route` |
| `llm_router_contributor_request_bytes_total` | Counter | `endpoint`, `model`, `route` |
| `llm_router_contributor_response_bytes_total` | Counter | `endpoint`, `model`, `route` |

Labels:

- `endpoint`: the `endpoints[].name` value from the config. It is empty
  when the router does not select a server.
- `model`: the model ID that the server sends in `GET /v1/models`. For vLLM,
  this is the `--served-model-name` value. It is empty for unknown models.
- `route`: the request path, for example `/v1/chat/completions`.
- `code`: the HTTP status code that the client gets.
- `outcome`: `completed`, `upstream_error`, `invalid_request`,
  `unknown_model`, `conflict`, `endpoint_unavailable`, `canceled`, `aborted`,
  `model_not_allowed`, `rate_limited`, or `concurrency_limited`.
  Auto routing adds `auto_unavailable` and `auto_incompatible`.
- `result`: `success` or `error`. For auto routing: `selected`, `single_candidate`,
  `fallback`, `pinned`, or an error result such as `selector_failed` or `no_candidate`.

To join router metrics with
[vLLM Fleet Dashboard](https://github.com/awlx/vllm-dashboard) metrics, use
the `model` label. Do not use `model_key`. `model_key` is the model key from
the dashboard config, and it can be different from the served model ID. If
the dashboard cannot find the served model name, its `model` label contains
the configured name. In this case, make the configured name the same as the
served model ID, or use `label_replace` in PromQL. The router `endpoint` label
and the dashboard `node` label are not the same. Map them with
`label_replace` if necessary.

Import the [router dashboard](docs/grafana-dashboard.json) into Grafana.
The optional [fleet overview](docs/grafana-overview.json) also needs
[vLLM Fleet Dashboard](https://github.com/awlx/vllm-dashboard).

Example dashboards with sample data:

![Router dashboard](docs/images/grafana-router.png)

![Fleet overview](docs/images/grafana-fleet.png)

## Tests

Dashboard tests need Node.js 22 or newer.

```sh
gofmt -l .
go test -race ./...
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...
node --test docs/refine-dashboards.test.mjs
```

`gofmt -l .` must show no files.

## License

[MIT](LICENSE).
