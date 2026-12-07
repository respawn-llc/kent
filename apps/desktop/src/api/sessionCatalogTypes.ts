export type SessionCategory = "main" | "subagent";

export type SessionGroup = "needs_attention" | "active" | "inactive";
export type SessionGroupEntryVersion = Readonly<{
  publisherID: string;
  entries: bigint;
}>;
export type SessionGroupMembership =
  | Readonly<{ group: "needs_attention"; entryVersion: SessionGroupEntryVersion }>
  | Readonly<{ group: Exclude<SessionGroup, "needs_attention">; entryVersion?: never }>;
export type SessionGroupInfo = SessionGroupMembership & Readonly<{ hasSessions: boolean }>;
export type SessionGroupEntry = SessionGroupMembership & Readonly<{ category: SessionCategory }>;

export const sessionCatalogPageSize = 50;
export type SessionCatalogSummary = Readonly<{
  id: string;
  shortID: bigint | null;
  category: SessionCategory;
  name: string | null;
  firstPromptPreview: string | null;
  updatedAt: number;
}>;
export type SessionCatalogPage = Readonly<{
  projectID: string;
  category: SessionCategory;
  sessions: readonly SessionCatalogSummary[];
  nextOffset: number | null;
  groupInfo?: SessionGroupInfo;
}>;
