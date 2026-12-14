import type { ComponentType, ReactElement, ReactNode } from "react";
import { Fragment, useEffect } from "react";
import { Trans, useTranslation } from "react-i18next";
import { useLocation, useNavigate } from "@tanstack/react-router";

import { ErrorState, LoadingState } from "@/ui";
import { ServerSetupGuide } from "./ServerSetupGuide";
import { useStartup } from "./useStartup";
import { ConnectionForm } from "@/shared/connection";

export type StartupGateProps = Readonly<{
  children: ReactNode;
  frame?: ComponentType<{ children: ReactNode }>;
}>;

export function StartupGate({ children, frame: Frame = Fragment }: StartupGateProps): ReactElement {
  const startup = useStartup();
  const location = useLocation();
  const navigate = useNavigate();
  const { t } = useTranslation();
  const updateRequired = startup.kind === "error" && startup.action === "update";

  useEffect(() => {
    if (!updateRequired) {
      return;
    }
    if (location.pathname === "/") {
      return;
    }
    void navigate({ to: "/", search: {}, replace: true });
  }, [location.pathname, navigate, updateRequired]);

  if (startup.kind === "ready") return <>{children}</>;
  return (
    <Frame>
      <div className="grid h-full min-h-0 w-full overflow-auto">
        {startup.kind === "loading" ? (
          <LoadingState chromePadding reveal={false} />
        ) : startup.kind === "server-missing" ? (
          <ServerSetupGuide detail={startup.detail} onCheckAgain={startup.retry} />
        ) : (
          <ErrorState
            body={
              startup.kind === "onboarding" ? (
                <Trans
                  i18nKey="startup.onboardingHelp"
                  components={{ command: <code className="font-mono" /> }}
                />
              ) : (
                startup.body
              )
            }
            details={startup.kind === "error" ? startup.details : null}
            chromePadding
            reveal={false}
            {...(updateRequired
              ? {}
              : {
                  onRetry: startup.retry,
                  retryLabel: t(
                    startup.kind === "error" && startup.action === "retry"
                      ? "app.retry"
                      : "startup.checkSetup",
                  ),
                })}
            title={t(startup.kind === "onboarding" ? "startup.onboardingTitle" : startup.titleKey)}
          >
            <ConnectionForm startup />
          </ErrorState>
        )}
      </div>
    </Frame>
  );
}
