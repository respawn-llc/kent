import { z } from "zod";

const sessionChatCatalogOriginSchema = z.object({
  category: z.enum(["main", "subagent"]),
});

export const sessionChatHistoryStateSchema = z.looseObject({
  sessionChat: z
    .object({
      catalogOrigin: sessionChatCatalogOriginSchema.nullable(),
      projectID: z.string().min(1),
      deliveredSessionID: z.string().min(1).nullable().optional(),
    })
    .nullable()
    .optional(),
});

export type SessionChatCatalogOrigin = z.output<typeof sessionChatCatalogOriginSchema>;
export type SessionChatHistoryState = z.output<typeof sessionChatHistoryStateSchema>;

export function resolveChatHistorySessionID(
  state: unknown,
  projectID: string,
  routeSessionID: string | null,
): string | null {
  const bookmark = sessionChatHistoryStateSchema.parse(state).sessionChat;
  return bookmark?.projectID === projectID ? (bookmark.deliveredSessionID ?? routeSessionID) : routeSessionID;
}
