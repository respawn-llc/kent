import type { ComponentType, ReactElement, ReactNode } from "react";
import { Fragment, useEffect, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { useAtomValue } from "@effect/atom-react";
import { useLocation, useNavigate } from "@tanstack/react-router";

import { ArrowUpCircle, ExternalLink, Server, ServerOff, Terminal } from "lucide-react";
import { Button, DisabledInteractionGuard, ErrorState, LoadingState } from "@/ui";
import { AppServicesProvider, useOpenExternalLink } from "@/app-facade";
import { serverSetupDocsUrl } from "@/shared/product-links";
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
      <StartupBlocker state={state} checking={checking} startup={startup} />
    </Frame>
  );
}

function StartupBlocker({
  startup,
  state,
  checking,
}: {
  startup: StartupViewModel;
  state: Exclude<StartupState, { kind: "loading" | "ready" }>;
  checking: boolean;
}) {
  const { t } = useTranslation();
  const openExternalLink = useOpenExternalLink();
  const [editing, setEditing] = useState(false);
  if (editing) {
    return (
      <ErrorState contentKey="address" icon={Server} title={t("startup.changeServer")}>
        <ConnectionForm
          startup={startup.connect}
          onBack={() => {
            setEditing(false);
          }}
        />
      </ErrorState>
    );
  }

  const presentation = () => {
    switch (state.kind) {
      case "server-missing":
        return {
          Icon: ServerOff,
          title: t("serverSetup.title"),
          body: (
            <>
              <p className="m-0">{t("serverSetup.body")}</p>
              <button
                type="button"
                className="inline-flex items-center justify-self-center gap-[var(--space-1)] text-[var(--color-primary)] hover:underline"
                onClick={() => {
                  openExternalLink(serverSetupDocsUrl);
                }}
              >
                {t("serverSetup.openDocs")} <ExternalLink size={14} />
              </button>
            </>
          ),
          action: t("app.retry"),
        };
      case "onboarding":
        return {
          Icon: Terminal,
          title: t("startup.onboardingTitle"),
          body: (
            <p className="m-0">
              <Trans
                i18nKey="startup.onboardingHelp"
                components={{ command: <code className="font-mono text-[var(--color-on-island)]" /> }}
              />
            </p>
          ),
          action: t("startup.checkSetup"),
        };
      case "error":
        return {
          Icon: state.action === "update" ? ArrowUpCircle : Server,
          title: t(state.titleKey),
          body: state.body,
          action: t(state.action === "check" ? "startup.checkSetup" : "app.retry"),
        };
    }
  };
  const { Icon, title, body, action } = presentation();
  return (
    <ErrorState
      contentKey={state.kind === "error" ? state.titleKey : state.kind}
      title={title}
      body={body}
      icon={Icon}
    >
      <DisabledInteractionGuard
        className="flex flex-wrap justify-center gap-[var(--space-2)] pt-[var(--space-2)]"
        disabled={checking}
        reason={t("startup.checking")}
      >
        <Button
          disabled={checking}
          onClick={() => {
            setEditing(true);
          }}
        >
          {t("startup.changeServer")}
        </Button>
        <Button variant="primary" disabled={checking} loading={checking} onClick={startup.retry}>
          {action}
        </Button>
      </DisabledInteractionGuard>
    </ErrorState>
  );
}
