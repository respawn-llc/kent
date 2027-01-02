import { useState, type ReactNode } from "react";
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
import { Button, ErrorState, LinearBar, Shimmer, Spinner, VirtualizedInfiniteList } from "@/ui";
import { openCodeMissingKey } from "./openCodeKeyRecovery";
import type { createSubscriptionUsageModel } from "./model";
import { presentUsageWindow } from "./presentation";
import "./subscriptionUsage.css";

export type UsageModel = ReturnType<typeof createSubscriptionUsageModel>;

const openingConnectionLimit = 5;
const estimatedConnectionHeight = 80;
type QuotaWindowSlot = Readonly<{ key: string; reset: boolean; breakdown: boolean }>;
const unknownQuotaLayout: readonly QuotaWindowSlot[] = [
  { key: "unknown-quota", reset: true, breakdown: false },
];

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
  const [openingLayout] = useState(() => {
    const rows = state.rows.slice(0, openingConnectionLimit);
    return rows.length === 0
      ? [{ key: "unknown-connection", windows: unknownQuotaLayout }]
      : rows.map(({ id, data }) => ({
          key: id,
          windows:
            data == null
              ? unknownQuotaLayout
              : data.windows.map((window) => ({
                  key: quotaWindowKey(window),
                  reset: window.resetAt !== null,
                  breakdown: presentUsageWindow(window, data.source).contributions !== null,
                })),
        }));
  });
  const showSection = placement === "chrome" || !state.hidden;
  const renderRow = (row: UsageRow, index: number) => (
    <ConnectionUsage key={row.id} row={row} index={index} count={state.rows.length} />
  );
  return (
    <section
      className="subscription-usage"
      data-placement={placement}
      data-omitted={showSection ? undefined : true}
    >
      <div className="subscription-usage-header">
        {showSection && (
          <UsageHeader
            failed={state.failed}
            busy={busy}
            rows={state.rows}
            retry={() => {
              retry(undefined);
            }}
          />
        )}
      </div>
      <div className="subscription-usage-viewport">
        <div className="subscription-usage-opening-layout" aria-hidden="true">
          {openingLayout.map(({ key, windows }, index) => (
            <ConnectionRow key={key} index={index} count={openingLayout.length} name={null}>
              {windows.length > 0 && <QuotaPlaceholder windows={windows} shimmer={false} />}
            </ConnectionRow>
          ))}
        </div>
        {showSection &&
          (placement === "chrome" && state.error === null && state.rows.length > 0 ? (
            <VirtualizedInfiniteList
              items={state.rows}
              getItemKey={(row) => row.id}
              renderItem={renderRow}
              estimateSize={() => estimatedConnectionHeight}
              hasNextPage={false}
              isFetchingNextPage={false}
              onLoadMore={() => undefined}
              rowSpacing="tight"
              getItemWrapperProps={() => ({ className: "pb-0!" })}
              className="subscription-usage-scroll"
            />
          ) : (
            <div className="subscription-usage-scroll">
              {state.error !== null ? (
                <ErrorState surface="plain" fullPage={false} body={usageFailureMessage(state.error, t)} />
              ) : state.rows.length === 0 && busy ? (
                <ConnectionRow index={0} count={1} name={null}>
                  <QuotaPlaceholder windows={unknownQuotaLayout} shimmer />
                </ConnectionRow>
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

function UsageHeader({
  failed,
  busy,
  rows,
  retry,
}: Readonly<{ failed: boolean; busy: boolean; rows: readonly UsageRow[]; retry(): void }>) {
  const { t } = useTranslation();
  return (
    <>
      <strong>{t("subscriptionUsage.title")}</strong>
      {failed ? (
        <Button
          onClick={retry}
          size="icon-sm"
          loading={busy}
          disabled={busy}
          className="transition-transform active:scale-90"
        >
          <RotateCw size={14} />
        </Button>
      ) : busy && !rows.some((row) => row.pending) ? (
        <Spinner size="sm" />
      ) : null}
    </>
  );
}

function ConnectionRow({
  index,
  count,
  name,
  children,
}: Readonly<{ index: number; count: number; name: ReactNode; children: ReactNode }>) {
  return (
    <div
      className="subscription-usage-connection"
      data-first={index === 0 || undefined}
      data-last={index + 1 === count || undefined}
    >
      <div className="subscription-usage-name">{name}</div>
      {children}
    </div>
  );
}

function ConnectionUsage({ row, index, count }: Readonly<{ row: UsageRow; index: number; count: number }>) {
  const { t } = useTranslation();
  return (
    <ConnectionRow
      index={index}
      count={count}
      name={
        <>
          <strong title={row.id}>{row.id}</strong>
          {row.data?.plan != null && <span title={row.data.plan}>{row.data.plan}</span>}
        </>
      }
    >
      {row.pending && <QuotaPlaceholder windows={unknownQuotaLayout} shimmer />}
      {row.data != null && <UsageWindows usage={row.data} />}
      {row.error !== null && (
        <div className="subscription-usage-error">{usageFailureMessage(row.error, t)}</div>
      )}
    </ConnectionRow>
  );
}

function usageFailureMessage(error: unknown, t: TFunction): string {
  if (error instanceof SubscriptionReadError) {
    const { goFailure } = error;
    if (goFailure === null) return t(`subscriptionUsage.errors.${error.kind}`);
    if (goFailure.reason === "missingKey") return openCodeMissingKey(t, goFailure);
    if (goFailure.reason === "temporarilyUnavailable") return t("subscriptionUsage.goTemporarilyUnavailable");
    return t(`subscriptionUsage.openCode.${goFailure.reason}`);
  }
  return requestFailureMessage(error, t, t("subscriptionUsage.errors.quota"));
}

function QuotaPlaceholder({
  windows,
  shimmer,
}: Readonly<{ windows: readonly QuotaWindowSlot[]; shimmer: boolean }>) {
  return (
    <div className="subscription-usage-placeholder" aria-hidden="true">
      <div className="subscription-usage-windows invisible">
        {windows.map(({ key, reset, breakdown }) => (
          <QuotaWindowLayout
            key={key}
            label={null}
            segments={[]}
            details={
              <>
                {breakdown && <span />}
                {reset && <span />}
              </>
            }
          />
        ))}
      </div>
      {shimmer && (
        <div className="absolute inset-0">
          <Shimmer loading className="h-full rounded-md">
            {null}
          </Shimmer>
        </div>
      )}
    </div>
  );
}

const clock = Atom.make(Stream.tick("1 second").pipe(Stream.mapEffect(() => Clock.currentTimeMillis)));

function quotaWindowKey(window: SubscriptionWindow) {
  return JSON.stringify([
    window.bucket,
    window.period ?? window.durationSeconds,
    window.limitName,
    window.meteredFeature,
  ]);
}

function UsageWindows({ usage }: Readonly<{ usage: SubscriptionUsage }>) {
  const [initialTime] = useState(Date.now);
  const tick = useAtomValue(clock);
  const now = AsyncResult.isSuccess(tick) ? tick.value : initialTime;
  if (usage.windows.length === 0) return null;
  return (
    <div className="subscription-usage-windows">
      {usage.windows.map((window) => (
        <UsageWindow key={quotaWindowKey(window)} window={window} source={usage.source} now={now} />
      ))}
    </div>
  );
}

function UsageWindow({
  window,
  source,
  now,
}: Readonly<{ window: SubscriptionWindow; source: SubscriptionUsage["source"]; now: number }>) {
  const { t, i18n } = useTranslation();
  const presentation = presentUsageWindow(window, source);
  const duration =
    window.period === undefined
      ? formatDuration(window.durationSeconds, i18n.language)
      : t(`subscriptionUsage.${window.period}`);
  return (
    <QuotaWindowLayout
      segments={presentation.segments}
      label={
        <>
          <span>
            {window.bucket === "additional" ? t("subscriptionUsage.additional", { duration }) : duration}
            {window.limitName === null ? null : ` · ${window.limitName}`}
            {window.meteredFeature === null ? null : ` · ${window.meteredFeature}`}
          </span>
          <span>
            {t(
              presentation.kind === "remaining"
                ? "subscriptionUsage.remaining"
                : "subscriptionUsage.consumed",
              {
                percent: new Intl.NumberFormat(i18n.language, { maximumFractionDigits: 1 }).format(
                  presentation.percent,
                ),
              },
            )}
          </span>
        </>
      }
      details={
        <>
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
        </>
      }
    />
  );
}

function QuotaWindowLayout({
  label,
  segments,
  details,
}: Readonly<{
  label: ReactNode;
  segments: Parameters<typeof LinearBar>[0]["segments"];
  details: ReactNode;
}>) {
  return (
    <div className="subscription-usage-window">
      <div className="subscription-usage-window-label">{label}</div>
      <LinearBar segments={segments} />
      <div className="subscription-usage-details">{details}</div>
    </div>
  );
}
