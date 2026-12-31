# Share inference through a hub

Run one hub behind HAProxy. Contributors connect to it over TLS on port 443.
Clients use the OpenAI API at `https://hub.example.org/v1`.
Contributors need outbound access only. A hub cannot also be a contributor.

**Trust both the hub operator and the contributors.** HAProxy terminates TLS.
The hub and the selected contributor can read prompts and answers. A public
key pin identifies the TLS endpoint, not the model or its operator.
Use isolated model servers for shared workloads. Do not share private tools,
private conversation stores, or servers that can fetch arbitrary local resources.

## Set up the hub

Use a separate directory for hub credentials. Keep it out of Git.
Create a user key for inference and a different key for each contributor:

```sh
llm-router users add -file users.json -name sam -models demo -rpm 30 -max-in-flight 2
llm-router contributors add -file contributors.json -name alice -models demo -max-in-flight 2
```

Each command prints its key once. Give users and contributors only their own
keys through a secure channel. The CLI stores salted hashes. New files have
mode `0600`. For a separate service account, give its group read access
(`0640`) and keep the files and directory writable only by the administrator.

Save as `hub.json`. Use absolute paths for systemd.

```json
{
  "listen": "127.0.0.1:1234",
  "hub": {
    "listen": "127.0.0.1:9095",
    "users_file": "users.json",
    "contributors_file": "contributors.json",
    "heartbeat_timeout_seconds": 45,
    "scheduling": "least_loaded"
  }
}
```

Run `llm-router -config hub.json`. Set the hostname and certificate path in
the [HAProxy example](../examples/haproxy/hub.cfg). Use a valid certificate
and its full chain. Check with `haproxy -c -f /etc/haproxy/haproxy.cfg`.
Expose only HTTPS. The two loopback listeners use HTTP and cleartext HTTP/2
respectively. Do not buffer request or response streams.

The hub rejects guest files, trusted CIDRs, exempt paths, static endpoints
and `auto_routing`. If configured, `LLM_ROUTER_API_KEY` authorizes only
`/metrics`, `/health` and `/ready` on loopback. HAProxy blocks these paths.
Neither the shared key nor a contributor credential authorizes inference.

## One-line onboarding

On a running systemd hub, add one contributor and reload the account files:

```sh
sudo llm-router contributors add -config /etc/llm-router/config.json -name alice -models demo && sudo systemctl reload llm-router
```

New contributors can sponsor **one personal user** by default. To opt out,
add `-allow-sponsor=false` to the add command. Existing accounts keep their
setting. Use `contributors update -name alice -allow-sponsor=true` with the
same config and reload to enable an existing account.

Give Alice only the contributor key in private. Publish the hub address
and approved public key fingerprint through a trusted channel. On Alice's
machine set `LLM_HUB_KEY` and `LLM_HUB_PIN` in the environment. Use
`sha256/` followed by the approved digest. Do not auto-accept a fingerprint
from the network. Run **one** of these commands in a private terminal:

```sh
llm-router contribute -hub hub.example.org:443 -endpoint http://127.0.0.1:8000 -models demo -name alice
```

For Docker, use a build with the quick-start flags and a network where
`model-server` resolves to the local backend. Run as a non-root user:

```sh
mkdir -p "$HOME/.llm-contributor" && docker run --rm --log-driver none --read-only --cap-drop ALL --security-opt no-new-privileges --user "$(id -u):$(id -g)" --network inference -v "$HOME/.llm-contributor:/state" -e LLM_HUB_KEY -e LLM_HUB_PIN llm-router-contributor:local contribute -hub hub.example.org:443 -endpoint http://model-server:8000 -models demo -name alice -state /state
```

The command verifies the hub, prints the personal inference key **once**
to stdout and stays connected without an inbound listener. Save that key
in a password manager. Use it at `https://hub.example.org/v1`, not the
contributor key. Key creation is local. Access starts only when the hub
accepts the contributor, a model and a worker. For accounts without
sponsorship use the config-based flow below without `sponsor_file`.

Use `-models a,b` or `-models '*'` and optionally `-max-in-flight 2`.
Set `LLM_BACKEND_KEY` only for a backend that needs it (also pass
`-e LLM_BACKEND_KEY` to Docker). `-ca-file` selects a private CA.
Do not combine quick-start flags with `-config`.

Keep `-state` outside the repository. It defaults to the OS user config
directory under `llm-router`. Its `identity/` directory holds `hub.pin`
and `sponsors.json`, not plaintext keys. Repeat the same command to reuse
them. To replace a lost personal key, stop the contributor, run
`llm-router sponsors rotate -file STATE/identity/sponsors.json -name alice`
and restart. Use a separate state directory for each hub.

## Connect a contributor

For Docker Compose, use the [contributor setup guide](../AGENTS.md).

Run these commands on the contributor machine, not on the hub.

```sh
llm-router hub inspect -address hub.example.org:443
```

Compare the `sha256/…` fingerprint with the hub operator over an independent
channel. The operator can compute it from the public leaf certificate:

```sh
openssl x509 -in cert.pem -pubkey -noout | openssl pkey -pubin -outform DER |
  openssl dgst -sha256 -binary | openssl base64 -A
```

The OpenSSL command prints the part after `sha256/`. After verification:

```sh
llm-router hub enroll -address hub.example.org:443 \
  -pin 'sha256/REPLACE_WITH_APPROVED_DIGEST' -file hub.pin
```

Enrollment checks the certificate again and never overwrites a pin. Give
the daemon read-only access. It checks the CA, hostname, HTTP/2 and leaf
public key before it sends credentials. For a private CA, use `-ca-file`
with both commands and `ca_file` in the contributor settings. A pin cannot
replace a valid certificate. Renewals with the same key keep working. For
a new key, verify it independently, enroll to a new file, change `pin_file`
and restart the contributor.

Set `LLM_HUB_KEY` in the contributor service environment to the contributor
key. Add `contributor` to the normal router configuration, for example:

```json
{
  "listen": "127.0.0.1:1234",
  "endpoints": [{"name": "local", "url": "http://127.0.0.1:8000"}],
  "contributor": {
    "hub": "hub.example.org:443",
    "pin_file": "hub.pin",
    "api_key_env": "LLM_HUB_KEY",
    "offer_models": ["demo"],
    "max_in_flight": 2,
    "local_priority": true
  }
}
```

Without imports, `llm-router contribute -config config.json` opens **no inbound
listener** and ignores `listen`. To also serve the normal local API, run
`llm-router -config config.json` instead. Keep the process running.
It owns the connection and retries after disconnects. Local routing does
not depend on hub availability.

- `offer_models` lists exact local IDs. `["*"]` includes future models
  and aliases, except `auto`. The hub also applies the contributor's
  `-models` list. Both sides must permit a model. No remote model is re-exported.
- The smaller slot limit wins (1 to 128). All models share the slots.
  `local_priority` gives local requests priority on the affected model.
  It does not interrupt a running request or reserve GPU memory.
- Only inference paths and JSON bodies cross the worker stream. Client
  authorization and cookies stay at the hub. Local upstream credentials
  stay at the contributor.

## Share spare capacity

Set `parallelism` on each endpoint to the number of requests that backend
can run at once. Count all aliases on the same endpoint together. For example:

```json
{"name":"local","url":"http://127.0.0.1:8000","parallelism":4}
```

Set these fields inside `contributor`:

```json
{
  "max_in_flight": 8,
  "max_in_flight_per_model": 2,
  "local_priority": true
}
```

With four independent backends, the hub can send up to two requests per
model and eight in total. On a four-slot backend, two local requests leave
two slots for the hub. Three leave one. Four leave none. The contributor
checks capacity again when each job arrives. It counts only traffic routed
through this instance and never interrupts a running job.

If `parallelism` is unknown, local priority pauses only the model in use.
Omit `max_in_flight_per_model` or set it to zero for a shared pool. Use
`"model_limits": {"demo": 1}` to override the contributor default for one ID.
The CLI equivalent of the default is `-max-in-flight-per-model 2`.

The hub administrator can also cap each model for a contributor:

```sh
llm-router contributors update -config hub.json -name alice -max-in-flight 8 -max-in-flight-per-model 2
```

Reload the hub account file. The smaller hub and contributor limits win.
User limits stay separate. Busy models stay in `GET /v1/models`; if all
providers are busy, inference waits if queuing is enabled. Otherwise it
returns `429` with `Retry-After`. A withdrawn
model disappears when no connected worker offers it. Older contributors
can still pause their entire pool. Upgrade the hub first.

Compare `llm_router_contributor_model_slots` with `llm_router_contributor_in_flight`
on the contributor. On the hub compare `llm_router_federation_model_slots`
with `llm_router_federation_model_in_flight`. Slot gauges are ceilings, not
free counts. Models share the global limit.

## Import hub models

Imports are off by default. To keep your existing client base URL, add these
fields to the existing `contributor` object and restart the local router:

```json
{
  "import_models": ["*"],
  "import_prefix": "hub/",
  "prefer_local": true
}
```

Run the normal `llm-router -config config.json` command. For a subset, set
`import_models` to the exact unprefixed IDs, for example `["demo","org/large"]`.
The CLI override is `-import-models demo,org/large`. With imports enabled,
the `contribute` subcommand starts an API on `127.0.0.1:1234` only. This
lets **all local processes** use the account if client authentication is off.
Use the normal authenticated router for shared hosts. A non-loopback
listener requires a client key or a guest file.

- Select `hub/demo` in the local model list. Only that explicit choice sends
  the request to the hub. The remote server receives `demo`. Its response
  keeps its original model name. Do not send private prompts.
- By default a local `demo` hides `hub/demo`. Set `prefer_local` to `false`
  to list both. Unprefixed names never fall back to the hub. Reserve the
  import prefix for remote models. Local `auto` never uses imports.
- Local guests require the **exact** prefixed name. A wildcard does not
  include imports. Guest limits still apply. Imported models are not offered
  back to the hub, and the hub excludes the caller from dispatch.
- The hub must allow sponsorship. The contributor must have a live worker
  and share a model. The hub supplies an in-memory credential scoped to
  the current session. No personal API key is required in the config.
  Imports and direct sponsored calls share **two concurrent requests per
  contributor**. This limit is separate from the number of slots offered.
- The model list updates at check-in. On disconnect, the router removes
  imports and continues serving local models. An older hub will return no
  imports. Update the hub and allow `POST /federation.v1.Federation/Import`
  on the same HTTP/2 backend as `CheckIn` and `Worker`.

## Sponsor one user

For config-based setup, confirm the contributor has `allow_sponsor=true`.
On the contributor machine, run:

```sh
llm-router sponsors add -file sponsors.json -name operator
```

Give this separate key to the named user. Add `"sponsor_file": "sponsors.json"`
inside `contributor` and restart the contributor. Only the name and salted
verifier travel over the control stream. The hub does not persist them.
The user can request any hub model, up to two requests at a time. This grants no
administration or monitoring access. New requests require a current lease,
a connected worker and at least one accepted model. Access stops when the hub
detects a disconnect, the offer becomes empty or the lease expires.

## Monitor a contributor

If the local API is running, scrape its existing `/metrics` endpoint.
For outbound-only mode the default is no listener. To enable a separate
metrics-only listener, set `contributor.metrics_listen` to `127.0.0.1:9096`
or use the CLI:

```sh
llm-router contribute -config config.json -metrics-listen 127.0.0.1:9096
```

Only literal loopback addresses are accepted. The listener serves only
`GET` and `HEAD` on `/metrics` and uses the router's normal authentication
rules. Without authentication any local process can read the metrics.
Container loopback is inside the container. Do not publish the port.
Do not combine this option with imports or the regular HTTP listener.

Expand **Contributor** in the [router dashboard](grafana-dashboard.json).
`llm_router_contributor_connected` indicates an active lease. `slots` is
the negotiated limit, not a count of idle workers. Both drop to zero at
disconnect. The latency panels require 20 observations per rate window.

- `llm_router_contributor_requests_total` counts incoming hub jobs only.
  Outcomes are `completed`, `rejected` (4xx), `upstream_error` (5xx),
  `aborted` and `canceled`. Code `0` means no status was sent.
- Request and response bytes count payload data, not gRPC framing.
  First-byte timing starts at job receipt and excludes error responses.
- `llm_router_requests_total` still counts local HTTP requests, including
  imported models with `endpoint="hub"`. Do not add the central hub's
  request totals to contributor totals for the same traffic.

## Operate the hub

```sh
llm-router users list -config hub.json
llm-router users update -config hub.json -name sam -models '*'
llm-router users rotate -config hub.json -name sam
llm-router contributors update -config hub.json -name alice -allow-sponsor=false
llm-router contributors disable -config hub.json -name alice
```

Use `enable`, `disable`, `rotate` or `remove` for each account type. Send
`SIGHUP` to the affected process after editing an account file. The hub
disconnects changed contributors. User changes apply to new requests.
Sponsor changes propagate at the next check-in. Restart for config changes.

The hub lists a model once even when several contributors offer it.
It uses available slots, relative load and response latency. Reuse a
16–128 character `X-LLM-Conversation-ID` (letters, digits, `_`, `-`) for
best-effort affinity among available contributors. Send full conversation
history. The hub does not transfer server-side state or replay requests.

### Waiting for a worker

By default, the hub returns `429` immediately when all eligible slots are busy.
To queue up to 10 requests per model for up to 120 seconds, add these fields
to the `hub` object and restart the hub:

```json
{
  "queue_timeout_seconds": 120,
  "max_queue_per_model": 10
}
```

Set both values (1–3600 seconds and 1–1024 requests) or omit both.
Each model has a first-in, first-out queue. Waiting requests hold their user
or sponsor slot, but no worker. The hub keeps request bodies in memory.
A disconnect removes the request. A full queue or an expired wait returns
`429` with `Retry-After`. User limits still apply immediately.
Allow time for both the wait and inference in client and proxy timeouts.
`llm_router_federation_queued` reports the depth of each nonempty queue.

Monitor `llm_router_federation_nodes`, `llm_router_federation_slots`,
`llm_router_federation_in_flight`, `llm_router_federation_heartbeat_timestamp_seconds`
and `llm_router_user_requests_total`. Check-in runs every third of the lease
timeout (default: 15 seconds).

For a loopback test with a temporary certificate, run
`python3 local-test/federation.py` from the repository root. It requires
Go, OpenSSL and HAProxy. No GPU or public listener is needed.
