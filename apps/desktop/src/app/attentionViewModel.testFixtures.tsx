import { useAtomValue } from "@effect/atom-react";
import type { NativeBridge } from "@app/native-bridge";
import { renderHook } from "@testing-library/react";
import { useQueryClient } from "@tanstack/react-query";
import { vi } from "bun:test";
import { useMemo, type ComponentType, type ReactNode } from "react";
import type * as Atom from "effect/reactivity/Atom";

import { SidebarRootOwner, useOwnedSidebarRoots } from "@/app-facade";
import { appI18n } from "@/i18n";
import type { AppProvidersProps } from "./AppProviders";
import { createAttentionViewModel } from "./AttentionViewModel";
import { SidebarProvider } from "./sidebarProvider";
import { sidebarDestinationPolicy } from "./sidebarDestinationPolicy";

type ModelOptions = Parameters<typeof createAttentionViewModel>[0];

export function withBasicNotifications(
  bridge: NativeBridge,
  notifications: NativeBridge["notifications"] = bridge.notifications,
): NativeBridge {
  return {
    ...bridge,
    capabilities: {
      ...bridge.capabilities,
      notifications: { ...bridge.capabilities.notifications, basic: true },
    },
    notifications,
  };
}

export function renderAttentionViewModel<Result>(
  Providers: ComponentType<AppProvidersProps>,
  { services, inputs }: Pick<ModelOptions, "services" | "inputs">,
  useObservation: (model: Atom.Type<ReturnType<typeof createAttentionViewModel>>) => Result,
) {
  const status = {
    push: vi.fn<ModelOptions["status"]["push"]>(),
    dismiss: vi.fn<ModelOptions["status"]["dismiss"]>(),
  };
  const openSessionChat = vi.fn<ModelOptions["openSessionChat"]>(async () => undefined);
  const wrapper = ({ children }: Readonly<{ children: ReactNode }>) => (
    <Providers services={services}>
      <SidebarProvider policy={sidebarDestinationPolicy}>
        <SidebarRootOwner>{children}</SidebarRootOwner>
      </SidebarProvider>
    </Providers>
  );
  const view = renderHook(
    () => {
      const roots = useOwnedSidebarRoots();
      const client = useQueryClient();
      const description = useMemo(
        () =>
          createAttentionViewModel({
            services,
            client,
            roots,
            status,
            t: appI18n.t,
            inputs,
            openSessionChat,
          }),
        [client, roots],
      );
      return useObservation(useAtomValue(description));
    },
    { wrapper },
  );
  return { view, status, openSessionChat };
}
