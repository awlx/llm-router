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

Start `llm-router contribute -config config.json`. This opens **no inbound
listener** and ignores `listen`. To also serve the normal local API, run
`llm-router -config config.json` instead. Keep the process running.
It owns the connection and retries after disconnects. Local routing does
not depend on hub availability.

- `offer_models` lists exact local IDs. `["*"]` includes future models
  and aliases, except `auto`. The hub also applies the contributor's
  `-models` list. Both sides must permit a model. No remote model is re-exported.
- The smaller slot limit wins (1 to 128). All models share the slots.
  `local_priority` pauses new remote work while local inference is active.
  It does not interrupt a running request or reserve GPU memory.
- Only inference paths and JSON bodies cross the worker stream. Client
  authorization and cookies stay at the hub. Local upstream credentials
  stay at the contributor.

## Sponsor one user

For config-based setup, confirm the contributor has `allow_sponsor=true`.
On the contributor machine, run:

```sh
llm-router sponsors add -file sponsors.json -name operator
```

Give this separate key to the named user. Add `"sponsor_file": "sponsors.json"`
inside `contributor` and restart the contributor. Only the name and salted
verifier travel over the control stream. The hub does not persist them.
The user can request any hub model, one request at a time. This grants no
administration or monitoring access. New requests require a current lease,
a connected worker and at least one accepted model. Access stops when the hub
detects a disconnect, the offer becomes empty or the lease expires.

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
When all slots are busy it returns `429` with `Retry-After`.

Monitor `llm_router_federation_nodes`, `llm_router_federation_slots`,
`llm_router_federation_in_flight`, `llm_router_federation_heartbeat_timestamp_seconds`
and `llm_router_user_requests_total`. Check-in runs every third of the lease
timeout (default: 15 seconds).

For a loopback test with a temporary certificate, run
`python3 local-test/federation.py` from the repository root. It requires
Go, OpenSSL and HAProxy. No GPU or public listener is needed.
