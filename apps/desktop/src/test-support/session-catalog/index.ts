import { create, decode, encode, type DescMessage } from "@app/server-api-contract";
import * as catalog from "@app/server-api-contract/gen/kent/api/project/session_catalog_pb";
import * as events from "@app/server-api-contract/gen/kent/api/workflow_definition/workflow_definition_pb";
import { QueryClient, type InfiniteData } from "@tanstack/react-query";
import { act, waitFor } from "@testing-library/react";
import { expect, vi } from "bun:test";
import type { SessionCatalogPage } from "@/api";
import { queryKeys } from "@/app-facade";
import { createTestServices, startupRoutes } from "../app-services";
import { deferred } from "../chat-runtime";
import { createBrowserNativeBridge } from "../native-bridge";
import { projectEventsFixture } from "../project-events";
export {
  createCatalogView,
  installCatalogNavigationMock,
  findGroupHeader,
  groupHeader,
  queryGroupHeader,
  selectCategory,
  sessionTargets,
} from "./view";

export const groups = [
  catalog.SessionGroup.NEEDS_ATTENTION,
  catalog.SessionGroup.ACTIVE,
  catalog.SessionGroup.INACTIVE,
] as const;
export const [attention, active, inactive] = groups;
export type Group = (typeof groups)[number];
export const main = catalog.SessionCategory.MAIN;
export const subagent = catalog.SessionCategory.SUBAGENT;
export type Category = typeof main | typeof subagent;
export const publisherID = "11111111-1111-4111-8111-111111111111";
export const nextPublisherID = "22222222-2222-4222-8222-222222222222";

export function session(name: string, index: number, category: Category = main) {
  const summary = create(catalog.SessionSummarySchema, {
    sessionId: `00000000-0000-4000-8000-${String(index).padStart(12, "0")}`,
    name,
    updatedAt: { seconds: BigInt(index + 1) },
  });
  return { ...summary, category };
}

export function sessions(prefix: string, start: number, count: number, category: Category = main) {
  return Array.from({ length: count }, (_, index) =>
    session(`${prefix} ${String(index + 1)}`, start + count - index, category),
  );
}

type Row = Readonly<{ projectID: string; group: Group; session: ReturnType<typeof session> }>;
type PageCall = Readonly<{
  request: catalog.SessionPageRequest;
  response: catalog.SessionPageResult;
  release(): void;
  reject(): void;
}>;

export function catalogFixture(native = false) {
  let rows: Row[] = [];
  const versions = new Map<string, bigint>();
  let publisher = publisherID;
  const methods = events.ProjectSubscriptionService.method;
  const requests: PageCall[] = [];
  let hold = false;
  let failure: Readonly<{ group: Group; offset: number }> | undefined;
  const bridge = createBrowserNativeBridge();
  const openWindow = vi.fn(async () => "created" as const);
  const services = createTestServices(
    [
      ...startupRoutes,
      {
        descriptor: catalog.SessionCatalogService.method.page,
        resultFactory: async (request) => {
          const params = decode(
            catalog.SessionPageRequestSchema,
            encode<DescMessage>(catalog.SessionPageRequestSchema, request),
          );
          const offset = params.offset ?? 0;
          const limit = params.limit ?? 50;
          const matching = rows
            .filter(
              (row) =>
                row.projectID === params.projectId &&
                row.session.category === params.category &&
                (params.group === undefined || row.group === params.group),
            )
            .map((row) => row.session)
            .sort((left, right) =>
              Number((right.updatedAt?.seconds ?? 0n) - (left.updatedAt?.seconds ?? 0n)),
            );
          const response = create(catalog.SessionPageResultSchema, {
            outcome: {
              case: "success",
              value: {
                projectId: params.projectId,
                category: params.category,
                sessions: matching.slice(offset, offset + limit),
                nextOffset: matching.length > offset + limit ? offset + limit : undefined,
                groupInfo:
                  params.group === undefined
                    ? undefined
                    : {
                        group: params.group,
                        hasSessions: matching.length > 0,
                        entryVersion:
                          params.group === attention
                            ? {
                                publisherId: publisher,
                                entries: versions.get(pair(params.projectId, params.category)) ?? 0n,
                              }
                            : undefined,
                      },
              },
            },
          });
          const pending = deferred<catalog.SessionPageResult>();
          requests.push({
            request: params,
            response,
            release: () => {
              pending.resolve(response);
            },
            reject: () => {
              pending.reject(new Error("Page unavailable"));
            },
          });
          if (failure?.group === params.group && failure?.offset === offset) {
            failure = undefined;
            throw new Error("Page unavailable");
          }
          return hold ? pending.promise : response;
        },
      },
    ],
    native
      ? {
          ...bridge,
          capabilities: { ...bridge.capabilities, dialogWindows: true },
          dialogs: { ...bridge.dialogs, openWindow },
        }
      : bridge,
  );
  vi.spyOn(services.api, "getProjectEdit").mockImplementation(async (projectID) => ({
    projectID,
    displayName: projectID,
    projectKey: "KNT",
  }));
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const observation = projectEventsFixture(services.transport);
  let openedStart: number | null = null;
  let peakPages = 0;
  queryClient.getQueryCache().subscribe(() => {
    peakPages = Math.max(peakPages, retainedPages());
  });

  function retainedPages() {
    return queryClient
      .getQueriesData<InfiniteData<SessionCatalogPage, number>>({ queryKey: queryKeys.allProjectCatalogs })
      .reduce((total, [, data]) => total + (Array.isArray(data?.pages) ? data.pages.length : 0), 0);
  }

  function setGroup(
    group: Group,
    members: readonly ReturnType<typeof session>[],
    projectID = "project-1",
    category: Category = main,
  ) {
    rows = rows.filter(
      (row) => row.projectID !== projectID || row.group !== group || row.session.category !== category,
    );
    rows.push(...members.map((member): Row => ({ projectID, group, session: member })));
  }

  function move(member: ReturnType<typeof session>, group: Group, projectID = "project-1") {
    rows = rows.map((row) =>
      row.projectID === projectID && row.session.sessionId === member.sessionId ? { ...row, group } : row,
    );
  }

  function version(entries: bigint, category: Category = main, projectID = "project-1") {
    versions.set(pair(projectID, category), entries);
  }

  async function emit(
    member: ReturnType<typeof session>,
    group?: Group,
    entries?: bigint,
    projectID = "project-1",
  ) {
    if (openedStart !== observation.startCount || observation.activeCount !== 1) return;
    await act(async () => {
      services.transport.emitDescriptor(
        methods.subscribe,
        methods.event,
        create(events.ProjectEventSchema, {
          projectId: projectID,
          resource: events.ProjectEventResource.WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG,
          action: events.ProjectEventAction.WORKFLOW_PROJECT_EVENT_ACTION_UPDATED,
          primaryEntityId: member.sessionId,
          occurredAt: { seconds: 1n },
          sessionGroupEntry:
            group === undefined
              ? undefined
              : {
                  category: member.category,
                  group,
                  entryVersion:
                    group === attention ? { publisherId: publisher, entries: entries ?? 0n } : undefined,
                },
        }),
      );
    });
  }

  async function expectCalls(count: number) {
    await waitFor(() => {
      expect(requests).toHaveLength(count);
    });
  }

  async function expectFirstPass(start = 0, category: Category = main, projectID = "project-1") {
    await expectCalls(start + 3);
    expect(
      requests
        .slice(start)
        .map(({ request }) => request.group)
        .sort(),
    ).toEqual([...groups].sort());
    for (const { request } of requests.slice(start)) {
      expect(request).toMatchObject({ projectId: projectID, category, offset: 0, limit: 50 });
    }
  }

  async function subscriptionStarted() {
    await waitFor(() => {
      expect(observation.activeCount).toBe(1);
    });
  }

  async function open() {
    await subscriptionStarted();
    openedStart = observation.startCount;
    await act(async () => {
      observation.open();
    });
  }

  return {
    services,
    queryClient,
    observation,
    requests,
    setGroup,
    move,
    version,
    replacePublisher(id: string) {
      publisher = id;
      versions.clear();
    },
    emit,
    expectCalls,
    expectFirstPass,
    subscriptionStarted,
    open,
    async failObservation() {
      openedStart = null;
      await act(async () => {
        observation.fail(new Error("Registration unavailable"));
      });
    },
    openWindow,
    get peakPages() {
      return peakPages;
    },
    holdPages(value: boolean) {
      hold = value;
    },
    failNextPage(group: Group, offset: number) {
      failure = { group, offset };
    },
    async release(start: number) {
      await act(async () => {
        for (const request of requests.slice(start)) request.release();
      });
    },
    retainedPages,
  };
}

function pair(projectID: string, category: number) {
  return `${projectID}:${String(category)}`;
}
