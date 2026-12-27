# Anthropic Messages adapter

Use the router origin as the Anthropic base URL, **without** `/v1`.
Select a model ID from `GET /v1/models`. The router does not translate
Claude model names into local model IDs.

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:1234
curl -fsS "$ANTHROPIC_BASE_URL/v1/messages" \
  -H "x-api-key: $ANTHROPIC_API_KEY" \
  -H 'anthropic-version: 2023-06-01' -H 'content-type: application/json' \
  -d '{"model":"demo","max_tokens":128,"messages":[{"role":"user","content":"Hello"}]}'
```

For Claude Code, set `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY` and
`ANTHROPIC_MODEL` to the router origin, your router key and an allowed
model ID. Set the client's auxiliary models to allowed IDs too. Use either
`x-api-key` or `Authorization: Bearer`, not both. Use HTTPS outside loopback.

## Behavior

- `POST /v1/messages` translates to `POST /v1/chat/completions`. It uses
  the existing model permissions, limits, auto selection and imports.
  Hub workers need only chat completions. Client credentials do not go
  to model servers. The router logs the original route.
- Send `system` as text or an array of text blocks. User messages support
  text and inline base64 JPEG, PNG, GIF and WebP images. Remote image URLs,
  documents, hosted tools and redacted thinking are not supported.
- Use custom `tools` with `input_schema`, `tool_choice`, assistant `tool_use`
  and text `tool_result` blocks. Put results before user text. The router
  never executes tools. For parallel calls, the adapter collects argument
  fragments and emits each complete tool block in index order.
- Set `stream: true` for Anthropic SSE events. Text and reasoning stream
  as they arrive. The backend must support OpenAI streaming. JSON replies,
  individual events and accumulated tool call data are limited to 32 MiB.
- `thinking` maps to `reasoning_effort` and optional `thinking_budget`.
  The backend must support these options. The adapter maps returned
  `reasoning_content` or `reasoning` to unsigned thinking blocks. It cannot
  generate Anthropic signatures. `output_config.format` supports JSON schema.
  Provider-specific beta features and cache hints have no effect.
- `POST /v1/messages/count_tokens` accepts the same input without
  `max_tokens`. It returns `{"input_tokens":N}` and the header
  `X-Token-Count-Estimated: true`. This is a local estimate, not a tokenizer:
  roughly four Unicode characters per token plus message overhead. Images
  and tool JSON can skew the estimate. No inference or selector runs.
  Generation uses upstream usage when available and estimates otherwise.

For an edge proxy, permit both POST paths and `x-api-key` on **only**
those paths. See the [HAProxy example](../examples/haproxy/hub.cfg).
Do not expose the router's monitoring routes.
