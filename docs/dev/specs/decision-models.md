## Configuration and invocation

To configure a Decision Model, the operator must select a model and a Provider Connection in `[decision]` through the normal configuration layers. Protocol, endpoint, credentials, and operation eligibility follow [Provider Connections](provider-connections.md#ownership-and-selection).

`decision.concurrency` must limit simultaneous Decision Model requests across all Sessions and workspaces on one server. The limit must default to eight. Kent must read this setting from global configuration only. Kent must reject `decision.concurrency` when it appears in shared workspace or private Main Workspace configuration. Kent must reject values other than positive integers. Task concurrency must not count against the limit. Setting the limit alone must not enable a Decision Model.

For every Decision Model feature, Kent must dispatch independent batches in parallel as soon as their inputs and capacity are available. This rule must also apply to each further split after provider overflow. Kent must send one request per batch rather than one per question. Kent must match answers to their original questions and combine results in input order regardless of completion order.

Each use of Decision Models must have its own `[decision.features.<feature>]` table for its `enabled` switch and feature-specific options. Each feature must define its own default. Disabling one feature must leave the shared model configuration and other features unchanged.

A workspace may enable a Decision feature for a team. For members who have no Decision Model configured, Kent must load the workspace and treat the feature as disabled.

If the named Decision Connection is missing, chat and Connection management must stay available. When a feature needs inference, Kent must identify the Connection authentication problem and apply the feature’s fallback and failure rules.

The `system_one` Connection type must use the same protocol for local oMLX and compatible hosted endpoints. Kent must support named yes-probability questions through this protocol. The operator must be able to choose an installed native Decision Model on oMLX without a cloud account. Each question must identify its answer within the batch. Kent must reject an incomplete or invalid batch response.

A System One Connection must send the standard request. Kent must handle overflow when the endpoint reports it.

The built-in Decision Model catalog must describe Jev and OpenAI GPT-6 Luna with their respective protocols and context windows. A catalog entry must not enable an unsupported protocol. An explicit context window must override the catalog value. An unknown model must require an explicit window.

Kent must support direct OpenAI Decisions and Perplexity Decisions Connections and OpenRouter decision routing. Each must accept the same named yes-probability questions.

Kent must apply the regular request retry policy to retryable Decision failures. After a terminal failure or exhausted retries, Kent may request equivalent structured output from Nano only when `[decision]` explicitly enables fallback and Nano is configured and available. Kent must never substitute the main model. A compaction that invokes Nano fallback must issue a transcript warning.

If a batch fails after applicable retries and Nano fallback, Kent must cancel the operation’s other batches and wait for them to stop. Kent must apply the feature’s failure rules without using partial results.
