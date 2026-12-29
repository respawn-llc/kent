import { createContext } from "react";
import type { MarkdownFileLinkTarget } from "./markdownLinkTarget";

export type MarkdownLinkActions = Readonly<{
  openExternal(url: string): void;
  openFile?: ((target: MarkdownFileLinkTarget) => void) | undefined;
}>;

export const MarkdownLinkContext = createContext<MarkdownLinkActions | null>(null);
