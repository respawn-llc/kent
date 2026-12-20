## Configuration and invocation

The optional `[decision]` configuration section must select a model and a Provider Connection through the normal configuration layers. Protocol, endpoint, credentials, and operation eligibility follow [Provider Connections](provider-connections.md#ownership-and-selection).

Each use of Decision Models must have its own `[decision.features.<feature>]` table for its `enabled` switch and feature-specific options. Each feature must define its own default. Disabling one feature must leave the shared model configuration and other features unchanged.

A workspace may enable a Decision feature for a team. For members who have no Decision Model configured, Kent must load the workspace and treat the feature as disabled.

If the named Decision Connection is missing, chat and Connection management must stay available. When a feature needs inference, Kent must identify the Connection authentication problem and apply the feature’s fallback and failure rules.

The `system_one` Connection type must use the same protocol for local oMLX and compatible hosted endpoints. Kent must support named yes-probability questions through this protocol. The operator must be able to choose an installed native Decision Model on oMLX without a cloud account. Each question must identify its answer within the batch. Kent must reject an incomplete or invalid batch response.

A System One Connection must send the standard request by default. When the operator enables `omlx_strict_overflow` on that Connection, Kent must ask oMLX to reject oversized input so Kent can split the batch.

The built-in Decision Model catalog must describe Jev and OpenAI GPT-6 Luna with their respective protocols and context windows. A catalog entry must not enable an unsupported protocol. An explicit context window must override the catalog value. An unknown model must require an explicit window.

Kent must support direct OpenAI Decisions and Perplexity Decisions Connections and OpenRouter decision routing. Each must accept the same named yes-probability questions.

Kent must apply the regular request retry policy to retryable Decision failures. After a terminal failure or exhausted retries, Kent may request equivalent structured output from Nano only when `[decision]` explicitly enables fallback and Nano is configured and available. Kent must never substitute the main model. A compaction that invokes Nano fallback must issue a transcript warning.
