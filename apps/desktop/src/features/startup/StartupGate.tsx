import type { ComponentType, ReactElement, ReactNode } from "react";
import { Fragment, useEffect } from "react";
import { Trans, useTranslation } from "react-i18next";
import { useAtomValue } from "@effect/atom-react";
import { useLocation, useNavigate } from "@tanstack/react-router";

import { Button, ErrorState, LoadingState } from "@/ui";
import { AppServicesProvider } from "@/app-facade";
import { ServerSetupGuide } from "./ServerSetupGuide";
import type { StartupState, StartupViewModel } from "./useStartup";
import { ConnectionForm } from "@/shared/connection";

export type StartupGateProps = Readonly<{
  children: ReactNode;
  startup: StartupViewModel;
  frame?: ComponentType<{ children: ReactNode }>;
}>;

export function StartupGate({ children, startup, frame: Frame = Fragment }: StartupGateProps): ReactElement {
  const state = useAtomValue(startup.state);
  const checking = useAtomValue(startup.checking);
  const connecting = useAtomValue(startup.connecting);
  const location = useLocation();
  const navigate = useNavigate();
  const updateRequired = state.kind === "error" && state.action === "update";

  useEffect(() => {
    if (!updateRequired) {
      return;
    }
    if (location.pathname === "/") {
      return;
    }
    void navigate({ to: "/", search: {}, replace: true });
  }, [location.pathname, navigate, updateRequired]);

  if (state.kind === "loading") {
    return (
      <Frame>
        <LoadingState contentWidth="full" chromePadding reveal={false} />
      </Frame>
    );
  }
  if (state.kind === "ready") {
    return <AppServicesProvider services={startup.target()}>{children}</AppServicesProvider>;
  }

  return (
    <Frame>
      <div className="grid h-full min-h-0 w-full overflow-auto">
        {state.kind === "server-missing" ? (
          <ServerSetupGuide
            detail={state.detail}
            onCheckAgain={startup.retry}
            connect={startup.connect}
            checking={checking || connecting}
          />
        ) : (
          <StartupError
            startup={state}
            retry={startup.retry}
            connect={startup.connect}
            checking={checking}
            connecting={connecting}
          />
        )}
      </div>
    </Frame>
  );
}

function StartupError({
  startup,
  retry,
  connect,
  checking,
  connecting,
}: {
  startup: Exclude<StartupState, { kind: "loading" | "ready" | "server-missing" }>;
  retry: () => void;
  connect: StartupViewModel["connect"];
  checking: boolean;
  connecting: boolean;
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
      title={t(startup.kind === "onboarding" ? "startup.onboardingTitle" : startup.titleKey)}
    >
      <div className="grid w-[min(28rem,75vw)] gap-[var(--space-6)] pt-[var(--space-2)]">
        <Button
          className="justify-self-center"
          variant="primary"
          disabled={checking || connecting}
          loading={checking && !connecting}
          onClick={() => {
            retry();
          }}
        >
          {t(
            startup.kind === "onboarding" || startup.action === "check" ? "startup.checkSetup" : "app.retry",
          )}
        </Button>
        <ConnectionForm startup={connect} checking={checking} />
      </div>
    </ErrorState>
  );
}
