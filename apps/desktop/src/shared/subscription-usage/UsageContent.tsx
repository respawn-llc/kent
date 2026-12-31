import { useState, type CSSProperties } from "react";
import { useAtomValue, useAtomSet } from "@effect/atom-react";
import * as Atom from "effect/reactivity/Atom";
import * as AsyncResult from "effect/reactivity/AsyncResult";
import * as Stream from "effect/Stream";
import * as Clock from "effect/Clock";
import { RotateCw } from "lucide-react";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";
import { SubscriptionReadError, type SubscriptionUsage, type SubscriptionWindow } from "@/api";
import { formatDuration, requestFailureMessage } from "@/app-facade";
import { AnimatedSize, Button, ErrorState, LinearBar, Shimmer, Spinner, VirtualizedInfiniteList } from "@/ui";
import type { createSubscriptionUsageModel } from "./model";
import { presentUsageWindow } from "./presentation";
import "./subscriptionUsage.css";

export type UsageModel = ReturnType<typeof createSubscriptionUsageModel>;

export function UsageContent({
  model,
  virtualized = false,
}: Readonly<{ model: UsageModel; virtualized?: boolean }>) {
  const { t } = useTranslation();
  const state = useAtomValue(model.state);
  const busy = useAtomValue(model.busy);
  const retry = useAtomSet(model.retry);
  const rows = state.rows.filter((row) => row.data !== null || row.error !== null);
  const showingPlaceholders = rows.some((row) => row.pending);
  const viewportStyle: CSSProperties & Record<"--usage-row-count", number> = {
    "--usage-row-count": Math.min(3, rows.length),
  };
  if (!virtualized && state.hidden) return null;
  return (
    <AnimatedSize className="justify-start" transition={{ type: "spring", bounce: 0.14 }}>
      <section className="subscription-usage">
        <header className="subscription-usage-header">
          <strong>{t("subscriptionUsage.title")}</strong>
          {showingPlaceholders ? null : state.failed ? (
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
          ) : busy ? (
            <Spinner size="sm" />
          ) : null}
        </header>
        {state.error !== null ? (
          <ErrorState surface="plain" fullPage={false} body={usageFailureMessage(state.error, t)} />
        ) : virtualized && rows.length > 0 ? (
          <div className="subscription-usage-viewport" style={viewportStyle}>
            <VirtualizedInfiniteList
              items={rows}
              getItemKey={(row) => row.id}
              renderItem={(row) => <ConnectionUsage row={row} />}
              estimateSize={() => 176}
              hasNextPage={false}
              isFetchingNextPage={false}
              onLoadMore={() => undefined}
              rowSpacing="tight"
              className="h-full min-h-0 overflow-x-hidden overflow-y-auto overscroll-contain"
            />
          </div>
        ) : (
          rows.map((row) => <ConnectionUsage key={row.id} row={row} />)
        )}
      </section>
    </AnimatedSize>
  );
}

type UsageRow = Atom.Type<UsageModel["state"]>["rows"][number];

function ConnectionUsage({ row }: Readonly<{ row: UsageRow }>) {
  const { t } = useTranslation();
  return (
    <div className="subscription-usage-connection">
      <div className="subscription-usage-name">
        <strong title={row.id}>{row.id}</strong>
        {row.data?.plan != null && <span title={row.data.plan}>{row.data.plan}</span>}
      </div>
      <Shimmer loading={row.pending} className="min-h-28 rounded-md">
        <div className="grid gap-[var(--space-3)]">
          {row.data != null && <UsageWindows usage={row.data} />}
          {row.error !== null && (
            <div className="subscription-usage-error">{usageFailureMessage(row.error, t)}</div>
          )}
        </div>
      </Shimmer>
    </div>
  );
}

function usageFailureMessage(error: unknown, t: TFunction): string {
  if (error instanceof SubscriptionReadError) return t(`subscriptionUsage.errors.${error.kind}`);
  return requestFailureMessage(error, t, t("subscriptionUsage.errors.quota"));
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
