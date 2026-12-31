import { MutationObserver, QueryObserver, skipToken, type QueryClient } from "@tanstack/react-query";
import * as Effect from "effect/Effect";
import * as Atom from "effect/reactivity/Atom";
import type { TFunction } from "i18next";

import {
  ChatOperationError,
  type ChatSessionTarget,
  type ChatSettingsTarget,
  type PendingWork,
  type PendingWorkIdentity,
} from "@/api";
import { mutationPendingAtom, queryAtom, type AppServices } from "@/app-facade";
import { showStatusToast } from "@/ui";
import { chatOperationFailureMessage } from "./chatSettingsPresentation";
import {
  composerReadOptions,
  composerRequestOptions,
  type ComposerTextRestoration,
} from "./ComposerDraftViewModel";

type DiscardInput = Readonly<{
  item: PendingWorkIdentity;
  restore(input: ComposerTextRestoration): void;
}>;
type DiscardRequest = DiscardInput &
  Readonly<{
    target: ChatSessionTarget;
    pending: QueryObserver<PendingWork, Error>;
  }>;

function refreshPending(observer: QueryObserver<PendingWork, Error>) {
  return observer.refetch({ cancelRefetch: false });
}

export function createComposerPendingViewModel({
  services,
  client,
  target,
  t,
  interactionRestricted,
}: Readonly<{
  services: AppServices;
  client: QueryClient;
  target: Atom.Atom<ChatSettingsTarget | null>;
  t: TFunction;
  interactionRestricted: Atom.Atom<boolean>;
}>) {
  const owner = crypto.randomUUID();
  const scope = Atom.make<string>(crypto.randomUUID());
  const report = (error: unknown) => {
    showStatusToast({
      id: "chat-pending-work",
      tone: "danger",
      title: chatOperationFailureMessage(t, error, "pending"),
    });
  };
  const current = Atom.make((get) => {
    const selected = get(target);
    const identity = get(scope);
    const observer = new QueryObserver<PendingWork, Error>(client, {
      ...composerReadOptions,
      staleTime: 0,
      queryKey: [
        "chat-composer-pending",
        owner,
        identity,
        selected?.kind === "session" ? selected.sessionID : null,
      ],
      queryFn:
        selected?.kind === "session" ? async () => services.api.chat.listPendingWork(selected) : skipToken,
    });
    return { observer, read: queryAtom(observer) };
  });
  const read = Atom.make((get) => get(get(current).read));
  const refresh = Atom.fn<undefined>()(
    (_, get) =>
      Effect.gen(function* () {
        if (get(target)?.kind !== "session") return;
        yield* Effect.promise(() => refreshPending(get(current).observer));
      }),
    { concurrent: true },
  );
  const hydrate = Atom.fn<undefined>()(
    (_, get) =>
      Effect.sync(() => {
        if (get(target)?.kind === "session") get.set(scope, crypto.randomUUID());
      }),
    { concurrent: true },
  );
  const stopKey = ["chat-composer-stop", owner];
  const stopObserver = new MutationObserver(client, {
    ...composerRequestOptions,
    mutationKey: stopKey,
    mutationFn: async (session: ChatSessionTarget) => services.api.chat.stop(session),
    onError: report,
  });
  const stopping = queryAtom(stopObserver);
  const stopPending = mutationPendingAtom(client, { mutationKey: stopKey });
  const stop = Atom.fn<{ onSuccess: () => void }>()(
    ({ onSuccess }, get) =>
      Effect.gen(function* () {
        const selected = get(target);
        if (selected?.kind !== "session") return;
        yield* Effect.tryPromise(async () => stopObserver.mutate(selected, { onSuccess })).pipe(
          Effect.ignore,
        );
      }),
    { concurrent: true },
  );
  const discardKey = ["chat-composer-discard", owner];
  const discardOptions = {
    ...composerRequestOptions,
    mutationKey: discardKey,
    mutationFn: async (input: DiscardRequest) =>
      services.api.chat.removePendingWork(input.target, input.item),
    onSuccess: (
      restoration: Awaited<ReturnType<AppServices["api"]["chat"]["removePendingWork"]>>,
      input: DiscardRequest,
    ) => {
      input.restore({ text: restoration.canonicalInput, direction: "append" });
      void refreshPending(input.pending);
    },
    onError: (error: unknown, input: DiscardRequest) => {
      if (error instanceof ChatOperationError && error.detail.kind === "pending_work_not_pending") {
        void refreshPending(input.pending);
        return;
      }
      report(error);
    },
  };
  const discardObserver = new MutationObserver(client, discardOptions);
  const discarding = queryAtom(discardObserver);
  const discardPending = Atom.family((identity: string) =>
    mutationPendingAtom(client, { mutationKey: [...discardKey, identity] }),
  );
  const discard = Atom.fn<DiscardInput>()(
    (input, get) =>
      Effect.gen(function* () {
        if (get(interactionRestricted)) return;
        const selected = get(target);
        if (selected?.kind !== "session") return;
        const { observer: pending } = get(current);
        discardObserver.setOptions({
          ...discardOptions,
          mutationKey: [...discardKey, input.item.toJSONValue()],
        });
        yield* Effect.tryPromise(async () =>
          discardObserver.mutate({ ...input, target: selected, pending }),
        ).pipe(Effect.ignore);
      }),
    { concurrent: true },
  );
  return {
    read,
    refresh,
    hydrate,
    stop,
    stopping,
    stopPending,
    discard,
    discarding,
    discardPending,
    interactionRestricted,
  } as const;
}
export type ComposerPendingViewModel = ReturnType<typeof createComposerPendingViewModel>;
