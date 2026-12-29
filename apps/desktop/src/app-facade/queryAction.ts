import { useAtomMount, useAtomSet, useAtomValue } from "@effect/atom-react";
import type {
  InfiniteQueryObserver,
  MutationObserver,
  MutationKey,
  MutationOptions,
  QueryClient,
  QueryObserver,
  QueryObserverResult,
  QueryKey,
} from "@tanstack/react-query";
import * as Effect from "effect/Effect";
import * as Atom from "effect/reactivity/Atom";
import { mutationPendingAtom, queryAtom } from "./queryAtom";

// Actions shared across mounts must check the same cache entry their readers observe.
export function submitKeyedMutation<A, E, V, C>(
  client: QueryClient,
  mutationKey: MutationKey,
  options: MutationOptions<A, E, V, C>,
  input: V,
) {
  return Effect.gen(function* () {
    if (client.isMutating({ mutationKey, exact: true }) > 0) return;
    yield* Effect.tryPromise(async () =>
      client
        .getMutationCache()
        .build(client, { ...options, mutationKey })
        .execute(input),
    ).pipe(Effect.ignore);
  });
}

export function keyedQueryAction<A, E, V = void, C = unknown>(
  client: QueryClient,
  mutationKey: MutationKey,
  options: MutationOptions<A, E, V, C>,
) {
  const filters = { mutationKey, exact: true };
  const submit = Atom.fn<V>()((input) => submitKeyedMutation(client, mutationKey, options, input), {
    concurrent: true,
  });
  return { submit, pending: mutationPendingAtom(client, filters) } as const;
}

export function queryReadActions<Q, E, A, D, K extends QueryKey>(observer: QueryObserver<Q, E, A, D, K>) {
  return {
    retry: guardedReadAction(observer, async () => observer.refetch()),
  } as const;
}

export function infiniteQueryReadActions<Q, E, A, K extends QueryKey, P>(
  observer: InfiniteQueryObserver<Q, E, A, K, P>,
) {
  return {
    ...queryReadActions(observer),
    nextPage: guardedReadAction(
      observer,
      async () => observer.fetchNextPage(),
      (result) => result.hasNextPage,
    ),
    previousPage: guardedReadAction(
      observer,
      async () => observer.fetchPreviousPage(),
      (result) => result.hasPreviousPage,
    ),
  } as const;
}

function guardedReadAction<R extends Pick<QueryObserverResult, "isEnabled" | "isFetching">>(
  observer: Readonly<{ getCurrentResult(): R }>,
  execute: () => Promise<unknown>,
  available: (result: R) => boolean = () => true,
) {
  return Atom.fn(
    () =>
      Effect.promise(async () => {
        const current = observer.getCurrentResult();
        if (current.isEnabled && !current.isFetching && available(current)) await execute();
      }),
    { concurrent: true },
  );
}

// The observer reports only its latest call. Each destination supplies its own
// mutation function, so earlier concurrent calls also count toward its spinner.
export function concurrentQueryAction<A, E, V, C>(
  client: QueryClient,
  observer: MutationObserver<A, E, V, C>,
) {
  const { mutationFn } = observer.options;
  if (!mutationFn) throw new Error("Concurrent actions require a mutation function");
  const pending = mutationPendingAtom(client, {
    predicate: (mutation) => mutation.options.mutationFn === mutationFn,
  });
  const submit = async (input: V) => {
    await observer.mutate(input).catch(() => undefined);
  };
  return { request: queryAtom(observer), pending, submit };
}

export function queryAction<A, E, V, C>(observer: MutationObserver<A, E, V, C>) {
  const request = queryAtom(observer);
  const action = Atom.fn<V>()(
    (input) =>
      Effect.gen(function* () {
        if (observer.getCurrentResult().isPending) return;
        yield* Effect.tryPromise(async () => observer.mutate(input)).pipe(Effect.ignore);
      }),
    { concurrent: true },
  );
  const reset = Atom.fn(() =>
    Effect.sync(() => {
      if (!observer.getCurrentResult().isPending) observer.reset();
    }),
  );
  return { request, submit: action, reset } as const;
}

export function useQueryAction<A, E, V, C>(model: ReturnType<typeof queryAction<A, E, V, C>>) {
  useAtomMount(model.request);
  return {
    ...useAtomValue(model.request),
    submit: useAtomSet(model.submit, { mode: "value" }),
    reset: useAtomSet(model.reset, { mode: "value" }),
  };
}
