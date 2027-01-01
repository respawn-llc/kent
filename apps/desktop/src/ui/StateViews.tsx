import { useEffect, useState, type ReactNode } from "react";
import { CircleAlert, Inbox, type LucideIcon } from "lucide-react";

import { AnimatedSwitch } from "./AnimatedReveal";
import { Button } from "./Button";
import { chromeContentPaddingClassName } from "./chromePadding";
import { cx } from "./classes";
import { Island } from "./Island";
import { Spinner } from "./Spinner";

export type LoadingStateProps = Readonly<{
  inset?: boolean;
  surface?: "island" | "plain";
  actions?: ReactNode;
  fullPage?: boolean;
  chromePadding?: boolean;
  contentWidth?: StateContentWidth;
  reveal?: boolean;
  appearanceDelayMs?: number;
  appearanceDelayKey?: string;
}>;

const defaultLoadingAppearanceDelayMs = 500;
const surfaceRevealClassName = "animate-[surface-reveal_var(--motion-normal)]";
const defaultLoadingAppearanceDelayKey = "global";
const delayedLoadingAppearanceKeys = new Set<string>();

export function LoadingState({
  inset,
  surface,
  actions,
  fullPage = true,
  chromePadding = false,
  contentWidth,
  reveal = true,
  appearanceDelayMs = defaultLoadingAppearanceDelayMs,
  appearanceDelayKey = defaultLoadingAppearanceDelayKey,
}: LoadingStateProps) {
  const visible = useOneShotDelayedAppearance(appearanceDelayMs, appearanceDelayKey);
  if (!visible) {
    return <LoadingPlaceholder chromePadding={chromePadding} fullPage={fullPage} />;
  }
  return (
    <StateIsland
      inset={inset}
      surface={surface}
      chromePadding={chromePadding}
      contentTestID="loading-state-content"
      contentWidth={contentWidth}
      fullPage={fullPage}
      icon={<Spinner testID="loading-state-spinner" />}
      iconClassName="text-[var(--color-primary)]"
      reveal={reveal}
      testID="loading-state"
      title={null}
      titleClassName="text-[var(--color-on-island)]"
    >
      {actions !== undefined ? <StateActions testID="loading-state-actions">{actions}</StateActions> : null}
    </StateIsland>
  );
}

function useOneShotDelayedAppearance(delayMs: number, key: string): boolean {
  const normalizedDelayMs = Math.max(0, delayMs);
  const [shouldDelay] = useState(() => normalizedDelayMs > 0 && !delayedLoadingAppearanceKeys.has(key));
  useEffect(() => {
    if (shouldDelay) delayedLoadingAppearanceKeys.add(key);
  }, [key, shouldDelay]);
  return useDelayedAppearance(shouldDelay ? normalizedDelayMs : 0);
}

export function useDelayedAppearance(delayMs = defaultLoadingAppearanceDelayMs): boolean {
  const normalizedDelayMs = Math.max(0, delayMs);
  const [visible, setVisible] = useState(normalizedDelayMs === 0);
  useEffect(() => {
    if (visible) return;
    const timer = window.setTimeout(() => {
      setVisible(true);
    }, normalizedDelayMs);
    return () => {
      window.clearTimeout(timer);
    };
  }, [normalizedDelayMs, visible]);

  return visible;
}

function LoadingPlaceholder({
  chromePadding,
  fullPage,
}: Readonly<{ chromePadding: boolean; fullPage: boolean }>) {
  return (
    <div
      aria-hidden="true"
      className={cx(
        "loading-state-placeholder",
        fullPage && "h-full min-h-0",
        fullPage && chromePadding && chromeContentPaddingClassName,
      )}
      data-testid="loading-state-placeholder"
    />
  );
}

export type EmptyStateProps = Readonly<{
  surface?: "island" | "plain";
  title: ReactNode;
  body: ReactNode;
  icon?: ReactNode;
  actions?: ReactNode;
  action?: ReactNode;
  children?: ReactNode;
  fullPage?: boolean;
  chromePadding?: boolean;
  contentWidth?: StateContentWidth;
  testID?: string;
}>;

export function EmptyState({
  surface,
  title,
  body,
  icon,
  actions,
  action,
  children,
  fullPage = true,
  chromePadding = false,
  contentWidth,
  testID = "empty-state",
}: EmptyStateProps) {
  const renderedActions = actions ?? action;
  return (
    <StateIsland
      surface={surface}
      chromePadding={chromePadding}
      contentTestID="empty-state-content"
      contentWidth={contentWidth}
      fullPage={fullPage}
      icon={icon ?? <Inbox size={28} strokeWidth={1.5} />}
      reveal={!fullPage}
      testID={testID}
      title={title}
      titleClassName="text-[var(--color-on-island)]"
      tone="secondary"
    >
      <p className="m-0 max-w-[52ch] text-[var(--color-muted)]">{body}</p>
      {children}
      {renderedActions !== undefined ? (
        <StateActions testID="empty-state-actions">{renderedActions}</StateActions>
      ) : null}
    </StateIsland>
  );
}

export type ErrorStateProps = Readonly<{
  contentKey?: string;
  inset?: boolean;
  surface?: "island" | "plain";
  icon?: LucideIcon;
  title?: ReactNode;
  body?: ReactNode;
  details?: ReactNode;
  retryLabel?: string;
  onRetry?: () => void;
  children?: ReactNode;
  fullPage?: boolean;
  chromePadding?: boolean;
  reveal?: boolean;
}>;

function ErrorContent({
  body = null,
  details = null,
  retryLabel,
  onRetry,
  children,
  fullPage,
}: ErrorStateProps) {
  return (
    <>
      {body === null ? null : fullPage === false ? (
        <p className="m-0 max-w-[52ch] text-[var(--color-on-island)]">{body}</p>
      ) : (
        <div className="grid min-w-0 gap-[var(--space-2)] text-balance leading-relaxed text-[var(--color-muted)] [overflow-wrap:anywhere]">
          {body}
        </div>
      )}
      {details !== null ? (
        <pre
          className="m-0 max-h-[220px] min-w-0 max-w-full overflow-auto whitespace-pre-wrap text-left font-mono text-sm text-[var(--color-muted)] [overflow-wrap:anywhere]"
          data-testid="error-state-details"
        >
          {details}
        </pre>
      ) : null}
      {children}
      {retryLabel !== undefined && onRetry !== undefined ? (
        <StateActions testID="error-state-actions">
          <Button onClick={onRetry} variant="primary">
            {retryLabel}
          </Button>
        </StateActions>
      ) : null}
    </>
  );
}

export function ErrorState(props: ErrorStateProps) {
  const {
    icon: Icon = CircleAlert,
    title = null,
    chromePadding = false,
    reveal = props.contentKey === undefined,
  } = props;
  if (props.fullPage === false) {
    return (
      <StateIsland
        inset={props.inset}
        surface={props.surface}
        chromePadding={chromePadding}
        contentTestID="error-state-content"
        contentWidth={undefined}
        fullPage={false}
        icon={<Icon size={28} strokeWidth={1.5} />}
        iconClassName="border-[color-mix(in_srgb,var(--color-error)_35%,transparent)] text-[var(--color-error)]"
        reveal={reveal}
        testID="error-state"
        title={title}
        titleClassName="text-[var(--color-error)]"
      >
        <ErrorContent {...props} />
      </StateIsland>
    );
  }
  const message = (
    <div
      className={cx(
        "grid min-w-0 justify-items-center gap-[var(--space-4)] text-center",
        reveal && surfaceRevealClassName,
      )}
    >
      <Icon className="text-[var(--color-primary)]" size={36} strokeWidth={1.5} />
      {title !== null ? (
        <h2 className="m-0 min-w-0 text-xl font-semibold text-balance [overflow-wrap:anywhere]">{title}</h2>
      ) : null}
      <ErrorContent {...props} />
    </div>
  );
  const size = "m-auto w-full min-w-0 max-w-[30rem]";
  return (
    <div
      className={cx(
        "flex h-full min-h-0 w-full min-w-0 overflow-auto",
        chromePadding
          ? chromeContentPaddingClassName
          : (props.inset === true || props.surface !== "plain") && "p-[var(--space-4)]",
      )}
      data-testid="error-state"
    >
      {props.surface === "plain" ? (
        <div className={size}>{message}</div>
      ) : (
        <Island className={cx(size, "p-[var(--space-6)]")} unpadded>
          <AnimatedSwitch contentKey={props.contentKey}>{message}</AnimatedSwitch>
        </Island>
      )}
    </div>
  );
}

type StateIslandProps = Readonly<{
  inset?: boolean | undefined;
  surface?: "island" | "plain" | undefined;
  children: ReactNode;
  chromePadding: boolean;
  contentTestID: string;
  contentWidth: StateContentWidth | undefined;
  fullPage: boolean;
  icon: ReactNode;
  iconClassName?: string;
  reveal: boolean;
  testID: string;
  title: ReactNode;
  titleClassName: string;
  tone?: "primary" | "secondary" | "floating";
}>;

type StateContentWidth = "default" | "full";

function StateIsland({
  children,
  contentTestID,
  contentWidth,
  icon,
  iconClassName,
  title,
  titleClassName,
  ...surfaceProps
}: StateIslandProps) {
  const content = (
    <div
      className={cx(
        "mx-auto grid justify-items-center gap-[var(--space-3)] text-center",
        contentWidth === "full" ? "w-full max-w-none" : "max-w-[560px]",
      )}
      data-testid={contentTestID}
    >
      <div
        aria-hidden="true"
        className={cx(
          "grid h-14 w-14 place-items-center rounded-full border border-[var(--color-outline)] bg-[var(--color-island-1)] text-[var(--color-muted)]",
          iconClassName,
        )}
        data-testid={`${surfaceProps.testID}-icon`}
      >
        {icon}
      </div>
      {title !== null ? (
        <h2 className={cx("m-0 text-[1.25rem] font-bold", titleClassName)}>{title}</h2>
      ) : null}
      <div className="grid max-w-full justify-items-center gap-[var(--space-2)]">{children}</div>
    </div>
  );
  return (
    <StateSurface {...surfaceProps} contentWidth={contentWidth}>
      {content}
    </StateSurface>
  );
}

function StateSurface({
  inset = false,
  surface = "island",
  children,
  chromePadding,
  contentWidth,
  fullPage,
  reveal,
  testID,
  tone = "floating",
}: Omit<StateIslandProps, "contentTestID" | "icon" | "iconClassName" | "title" | "titleClassName">) {
  const revealClassName = reveal && surfaceRevealClassName;
  if (surface === "plain") {
    return (
      <div
        className={cx(
          "grid min-w-0 place-items-center",
          inset && "p-[var(--space-4)]",
          fullPage && "h-full min-h-0",
          chromePadding && chromeContentPaddingClassName,
          revealClassName,
        )}
        data-testid={testID}
      >
        {children}
      </div>
    );
  }
  if (fullPage) {
    return (
      <div
        className={cx(
          "grid h-full min-h-0 overflow-hidden place-items-center",
          chromePadding && chromeContentPaddingClassName,
        )}
        data-testid={testID}
      >
        <Island
          className={cx("grid h-full min-h-0 w-full place-items-center overflow-hidden", revealClassName)}
          data-testid={`${testID}-island`}
          floatingWidth={contentWidth === "full" ? "full" : "default"}
          tone={tone}
        >
          {children}
        </Island>
      </div>
    );
  }
  return (
    <Island className={cx("grid place-items-center", revealClassName)} data-testid={testID} tone={tone}>
      {children}
    </Island>
  );
}

function StateActions({ children, testID }: Readonly<{ children: ReactNode; testID: string }>) {
  return (
    <div
      className="flex flex-wrap items-center justify-center gap-[var(--space-2)] pt-[var(--space-1)]"
      data-testid={testID}
    >
      {children}
    </div>
  );
}
