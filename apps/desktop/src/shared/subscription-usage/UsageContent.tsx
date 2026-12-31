import { useState, type CSSProperties } from "react";
import { useAtomValue, useAtomSet } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as AsyncResult from "effect/reactivity/AsyncResult";
import * as Stream from "effect/Stream";
import * as Clock from "effect/Clock";
import { RotateCw } from "lucide-react";
import { useTranslation } from "react-i18next";
import { errorMessage, type SubscriptionUsage, type SubscriptionWindow } from "@/api";
import { formatDuration } from "@/app-facade";
import { Button, ErrorState, LinearBar, Shimmer, Spinner, VirtualizedInfiniteList } from "@/ui";
import type { createSubscriptionUsageModel } from "./model";
import { presentUsageWindow } from "./presentation";
import "./subscriptionUsage.css";

export type UsageModel = ReturnType<typeof createSubscriptionUsageModel>;

export function UsageContent({
  model,
  placement,
}: Readonly<{ model: UsageModel; placement: "chrome" | "chat" }>) {
  const { t } = useTranslation();
  const state = useAtomValue(model.state);
  const busy = useAtomValue(model.busy);
  const retry = useAtomSet(model.retry);
  // Opening establishes the viewport. A later catalog or quota result changes
  // its contents without changing the size of the open popover.
  const [viewportRows] = useState(() =>
    placement === "chrome" ? Math.max(1, Math.min(5, state.rows.length)) : 1,
  );
  const showSection = placement === "chrome" || !state.hidden;
  const viewportStyle: CSSProperties & Record<"--usage-row-count", number> = {
    "--usage-row-count": viewportRows,
  };
  const renderRow = (row: UsageRow, index: number) => (
    <ConnectionUsage key={row.id} row={row} hasNextRow={index + 1 < state.rows.length} />
  );
  return (
    <section
      className="subscription-usage"
      data-placement={placement}
      data-omitted={showSection ? undefined : true}
      style={viewportStyle}
    >
      <div className="subscription-usage-header">
        {showSection && (
          <>
            <strong>{t("subscriptionUsage.title")}</strong>
            {state.failed ? (
              <Button
                onClick={() => {
                  retry(undefined);
                }}
                size="icon-sm"
                loading={busy}
                disabled={busy}
                className="transition-transform active:scale-90"
              >
                <RotateCw size={14} />
              </Button>
            ) : busy && !state.rows.some((row) => row.pending) ? (
              <Spinner size="sm" />
            ) : null}
          </>
        )}
      </div>
      <div className="subscription-usage-viewport">
        {showSection &&
          (placement === "chrome" && state.error === null ? (
            <VirtualizedInfiniteList
              items={state.rows}
              getItemKey={(row) => row.id}
              renderItem={renderRow}
              estimateSize={() => 176}
              hasNextPage={false}
              isFetchingNextPage={false}
              onLoadMore={() => undefined}
              rowSpacing="tight"
              className="subscription-usage-scroll"
            />
          ) : (
            <div className="subscription-usage-scroll">
              {state.error !== null ? (
                <ErrorState surface="plain" fullPage={false} body={errorMessage(state.error)} />
              ) : (
                state.rows.map(renderRow)
              )}
            </div>
          ))}
      </div>
    </section>
  );
}

type UsageRow = Atom.Type<UsageModel["state"]>["rows"][number];

function ConnectionUsage({ row, hasNextRow }: Readonly<{ row: UsageRow; hasNextRow: boolean }>) {
  return (
    <div className="subscription-usage-connection" data-has-next-row={hasNextRow || undefined}>
      <div className="subscription-usage-name">
        <strong title={row.id}>{row.id}</strong>
        {row.data?.plan != null && <span title={row.data.plan}>{row.data.plan}</span>}
      </div>
      <Shimmer loading={row.pending} className="min-h-28 rounded-md">
        <div className="grid gap-[var(--space-3)]">
          {row.data != null && <UsageWindows usage={row.data} />}
          {row.error !== null && <div className="subscription-usage-error">{errorMessage(row.error)}</div>}
        </div>
      </Shimmer>
    </div>
  );
}

const clock = Atom.make(Stream.tick("1 second").pipe(Stream.mapEffect(() => Clock.currentTimeMillis)));

function UsageWindows({ usage }: Readonly<{ usage: SubscriptionUsage }>) {
  const [initialTime] = useState(Date.now);
  const tick = useAtomValue(clock);
  const now = AsyncResult.isSuccess(tick) ? tick.value : initialTime;
  return usage.windows.map((window) => (
    <UsageWindow
      key={JSON.stringify([window.bucket, window.durationSeconds, window.limitName, window.meteredFeature])}
      window={window}
      source={usage.source}
      now={now}
    />
  ));
}

function UsageWindow({
  window,
  source,
  now,
}: Readonly<{ window: SubscriptionWindow; source: SubscriptionUsage["source"]; now: number }>) {
  const { t, i18n } = useTranslation();
  const presentation = presentUsageWindow(window, source);
  return (
    <div className="subscription-usage-window">
      <div className="subscription-usage-window-label">
        <span>
          {window.bucket === "additional"
            ? t("subscriptionUsage.additional", {
                duration: formatDuration(window.durationSeconds, i18n.language),
              })
            : formatDuration(window.durationSeconds, i18n.language)}
          {window.limitName === null ? null : ` · ${window.limitName}`}
          {window.meteredFeature === null ? null : ` · ${window.meteredFeature}`}
        </span>
        <span>
          {t(
            presentation.kind === "remaining" ? "subscriptionUsage.remaining" : "subscriptionUsage.consumed",
            {
              percent: new Intl.NumberFormat(i18n.language, { maximumFractionDigits: 1 }).format(
                presentation.percent,
              ),
            },
          )}
        </span>
      </div>
      <LinearBar segments={presentation.segments} />
      {(window.resetAt !== null || presentation.contributions !== null) && (
        <div className="subscription-usage-details">
          {presentation.contributions !== null && (
            <span>{t("subscriptionUsage.breakdown", presentation.contributions)}</span>
          )}
          {window.resetAt !== null && (
            <span>
              {t("subscriptionUsage.reset", {
                duration: formatDuration(Math.max(0, (window.resetAt - now) / 1000), i18n.language),
              })}
            </span>
          )}
        </div>
      )}
    </div>
  );
}
