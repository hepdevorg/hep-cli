# Changelog

## Unreleased

### Changed

- Each gateway model is configured on the wire the gateway prefers for it: the first entry of
  its `supported_endpoint_types` (Messages, Responses or Chat Completions). omp, Pi and
  OpenCode, in key mode and through the login extensions, now use Responses where the gateway
  lists it first, so the payer the listing shows is the one that pays. Chat Completions remains
  only for models the gateway serves on Chat.
- omp, Pi and OpenCode get each model's output limit (`max_output_tokens`), input modalities and
  thinking efforts from the listing: Pi `maxTokens`, `input` and `thinkingLevelMap`; omp
  `thinking` (`anthropic-adaptive`, `budget` or `effort`), `input` and `maxTokens`; OpenCode a
  per-model `package`, `capabilities` (input and, in key mode, `reasoning`) and `limit.output`.
- Codex in key mode reads the gateway's live catalog (`model_catalog_url`,
  `<gateway>/v1/codex/models`) like login mode. hep no longer writes `<provider>.models.json` or
  runs `codex debug models`, and refuses a `model_catalog_json` in either mode.
- The version error for Pi names `@earendil-works/pi-coding-agent`; the older
  `@mariozechner/pi-coding-agent` also installs `pi`.

### Added

- Claude Code gets `modelOverrides` mapping each Claude model's `native_model_id` to its gateway
  ID, so it sizes the model and resolves `opus`/`sonnet`/`haiku` as for Anthropic's own IDs.
- Claude Code gets `ENABLE_PROMPT_CACHING_1H=1` when a Claude model bills to the person's own
  subscription (`hep_credential.billing` `provider_subscription`).
