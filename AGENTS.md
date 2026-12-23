# Set up an inference contributor

Use this procedure to connect **a contributor**, not to deploy a hub.
Run the commands on the contributor machine. Use a version of `llm-router`
that includes `hub inspect` and `hub enroll`. Do not assume that a published
image includes these commands.

## Before you start

- Confirm the hub `host:port`, the approved TLS public key fingerprint,
  the local model API URL, the exact model IDs to share and the slot limit.
  Confirm the offered capacity. Get approval before sharing all models.
- The hub and the selected inference provider can read prompts and answers.
  Use a backend isolated from private data, tools and stored conversations.
  Do not expose a private network or give the hub direct backend access.
- The operator must supply a **contributor** key, not a user, guest, sponsor
  or model-server key. Never ask for keys in chat. Have the operator enter
  them locally. Never print environment files, inspect container environments,
  enable shell tracing, or commit deployment files.
- If a router already serves local clients, preserve its configuration.
  Use a separate Compose project or follow the native instructions below.
  Do not restart an existing service or run live inference without approval.

## One-line onboarding

For a single backend, prefer the [native or Docker quick start](docs/federation.md#one-line-onboarding).
Use `contribute -h` to confirm support for `-hub` and `-state`. Ask the
operator to export `LLM_HUB_KEY` and the independently approved
`LLM_HUB_PIN` and run the command in a private terminal. Do not capture
stdout: the first run prints the personal inference key once. For Docker
use `--log-driver none` and a dedicated writable state mount. Keep the
same mount on restart. Do not replace an existing identity automatically.
For multiple backends or accounts without sponsorship use the setup below.

## Optional local imports

Only enable imports with the operator's approval. See [Import hub models](docs/federation.md#import-hub-models).
Keep the normal local router command and base URL for existing clients.
Use `hub/` names for remote inference. Never switch private traffic to a
remote model automatically. `contribute` with imports opens a loopback API;
without imports it remains outbound-only. The Compose example below is
outbound-only. Its container loopback is not the host loopback.

For monitoring use [contributor metrics](docs/federation.md#monitor-a-contributor).
Leave the optional loopback listener off unless the operator requests it.

## Docker Compose

Run as a non-root user with Docker access. From the repository root:

```sh
cd examples/contributor
umask 077
mkdir -p secrets/config
export ROUTER_UID="$(id -u)" ROUTER_GID="$(id -g)"
test "$ROUTER_UID" -ne 0
docker build -t llm-router-contributor:local ../..
```

The image has no shell. Run CLI commands directly through its entrypoint.
Use a separate, temporary writable mount for enrollment. The running service
gets a read-only configuration directory. `llm-router contribute` opens
no listening sockets. Do not add `ports`, inbound firewall rules or a VPN.
The image's `EXPOSE 1234` metadata is for the separate local API mode.

```sh
hub=hub.example.org:443
router_cli() {
  docker run --rm --user "$ROUTER_UID:$ROUTER_GID" \
    -v "$PWD/secrets/config:/etc/llm-router" llm-router-contributor:local "$@"
}
router_cli hub inspect -address "$hub"
```

**Stop until the operator verifies the fingerprint independently.** Compare
it with the SHA-256 SPKI fingerprint of the public TLS endpoint, usually
HAProxy. Do not pipe `inspect` into `enroll` or auto-accept a changed key.
On first setup only:

```sh
router_cli hub enroll -address "$hub" \
  -pin 'sha256/REPLACE_WITH_APPROVED_DIGEST' -file /etc/llm-router/hub.pin
cp -n config.example.json secrets/config/config.json
```

For a private CA, put the public CA PEM in `secrets/config/`. Pass
`-ca-file /etc/llm-router/ca.pem` to both commands and set `contributor.ca_file`
to that path. Never disable certificate or hostname verification.

Edit the private copy of the [example configuration](examples/contributor/config.example.json):

1. Set `contributor.hub` to the exact enrolled address, including the port.
2. Set `endpoints[].url` to a model server reachable **from the container**.
   The example hostname `model-server` requires a shared Docker network.
   For an existing network, add a private `compose.override.yaml` in this
   directory with the following contents. Replace `inference` with its name.

   ```yaml
   networks:
     default:
       external: true
       name: inference
   ```

   The network must allow outbound TLS to the hub. Container loopback is
   not the host. For Docker Desktop, use `host.docker.internal` for a
   reachable host backend. Do not publish the model port to the Internet.
3. Set `offer_models` to `["model-a", "model-b"]` or `["*"]`. The wildcard
   includes future models and aliases. Only models permitted by both
   operators are shared. `auto` is not exported.
4. Set `max_in_flight` to the approved **total** capacity. The hub can
   reduce it. `local_priority` sees only local requests through this same
   router process, not independent traffic to the backend.
5. Have the operator create `secrets/contributor.env` with mode `0600`.
   It must contain `LLM_HUB_KEY=` followed by the contributor key. If the
   backend requires authentication, use a different variable in that file
   and set the endpoint's `api_key_env` to its name. Docker administrators
   can access container environment variables.

```sh
docker compose -p llm-contributor config --quiet
docker compose -p llm-contributor up -d --no-build
docker compose -p llm-contributor ps
docker compose -p llm-contributor logs --tail=30 contributor
```

Use the same UID, GID and project name in later shells. Do not run
`docker compose config` without `--quiet`: it can print secrets.

## Native service

Use `llm-router hub inspect` and `llm-router hub enroll` with the same
arguments instead of `router_cli`. Use absolute file paths. Give the service
read access, not write access. Add only the `contributor` block to an existing
router config and supply `LLM_HUB_KEY` through the service environment.
For outbound-only operation start `llm-router contribute -config /etc/llm-router/config.json`.
If an existing router must also serve local clients, keep its normal
`llm-router -config /etc/llm-router/config.json` command. Both modes maintain
outbound streams. Neither requires an inbound connection from the hub.

## Optional sponsored user

New contributors can sponsor one user by default. Existing accounts keep
their setting. For manual setup only, confirm `allow_sponsor=true` and have
the contributor operator run this command in a **private terminal**. It prints a key once.

```sh
router_cli sponsors add -file /etc/llm-router/sponsors.json -name operator
```

Set `contributor.sponsor_file` to `/etc/llm-router/sponsors.json` and recreate
the contributor. The one sponsored user can use all hub models only while
this contributor has a live worker and an accepted offer. It cannot administer
the hub. For `disable`, `enable`, `rotate` or `remove`, use the same file and
name, then run `docker compose -p llm-contributor kill -s SIGHUP contributor`.
For native installations use `llm-router sponsors` and signal the service.

## Verify and roll back

- Check for local discovery and `federation: registered` in the logs.
  Registration alone does not prove the hub accepted a model. Ask the
  operator to verify the contributed models and slots. Use a separate
  authorized user key for a permitted short completion. The contributor
  key must never be used for client inference.
- On certificate failure, check the hostname, CA chain, HTTP/2 negotiation
  and approved key. For a legitimate key change, enroll to a new file,
  update `pin_file`, then recreate the service. Keep the old pin for rollback.
- For config or environment changes use `docker compose -p llm-contributor up
  -d --no-build --force-recreate`. To withdraw, use `docker compose -p
  llm-contributor down`. Do not remove the model server or its volumes.
  For a native router restore the original config and restart only that router
  in an approved idle window.
- For local testing without a real hub, run `python3 local-test/federation.py`
  from the repository root. See [hub configuration and trust](docs/federation.md).
