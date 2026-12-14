import type { ComponentType, ReactElement, ReactNode } from "react";
import { Fragment, useEffect } from "react";
import { Trans, useTranslation } from "react-i18next";
import { useLocation, useNavigate } from "@tanstack/react-router";

import { Button, ErrorState, LoadingState } from "@/ui";
import { ServerSetupGuide } from "./ServerSetupGuide";
import { useStartup, type EndpointFactory } from "./useStartup";
import { AppServicesProvider } from "@/app-facade";
import { ConnectionForm } from "@/shared/connection";

export type StartupGateProps = Readonly<{
  children: ReactNode;
  servicesForEndpoint: EndpointFactory;
  frame?: ComponentType<{ children: ReactNode }>;
}>;

export function StartupGate({
  children,
  servicesForEndpoint,
  frame: Frame = Fragment,
}: StartupGateProps): ReactElement {
  const startup = useStartup(servicesForEndpoint);
  const location = useLocation();
  const navigate = useNavigate();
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

  if (startup.kind === "ready")
    return <AppServicesProvider services={startup.services}>{children}</AppServicesProvider>;
  return (
    <Frame>
      <div className="grid h-full min-h-0 w-full overflow-auto">
        {startup.kind === "loading" ? (
          <LoadingState contentWidth="full" chromePadding reveal={false} />
        ) : startup.kind === "server-missing" ? (
          <ServerSetupGuide
            detail={startup.detail}
            onCheckAgain={startup.retry}
            connect={startup.connect}
            checking={startup.checking || startup.connecting}
          />
        ) : (
          <StartupError startup={startup} />
        )}
      </div>
    </Frame>
  );
}

function StartupError({
  startup,
}: {
  startup: Extract<ReturnType<typeof useStartup>, { kind: "onboarding" | "error" }>;
}) {
  const { t } = useTranslation();
  return (
    <ErrorState
      contentWidth="full"
      body={
        startup.kind === "onboarding" ? (
          <Trans
            i18nKey="startup.onboardingHelp"
            components={{
              command: (
                <code className="rounded-[var(--radius-s)] bg-[var(--color-island-2)] px-1.5 py-0.5 font-mono" />
              ),
            }}
          />
        ) : (
          startup.body
        )
      }
      details={startup.kind === "error" ? startup.details : null}
      chromePadding
      reveal={false}
      {...(startup.kind === "onboarding" || startup.action === "update"
        ? {}
        : {
            onRetry: startup.retry,
            retryLabel: t(startup.action === "retry" ? "app.retry" : "startup.checkSetup"),
          })}
      title={t(startup.kind === "onboarding" ? "startup.onboardingTitle" : startup.titleKey)}
    >
      <div className="grid w-[min(28rem,75vw)] gap-[var(--space-6)] pt-[var(--space-2)]">
        {startup.kind === "onboarding" && (
          <Button
            className="justify-self-center"
            variant="primary"
            disabled={startup.checking || startup.connecting}
            loading={startup.checking && !startup.connecting}
            onClick={() => {
              startup.retry();
            }}
          >
            {t("startup.checkSetup")}
          </Button>
        )}
        <ConnectionForm startup={startup.connect} checking={startup.checking} />
      </div>
    </ErrorState>
  );
}
