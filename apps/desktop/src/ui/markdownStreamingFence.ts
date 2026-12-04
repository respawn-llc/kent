import type remarkParse from "remark-parse";
import type { Plugin } from "unified";

type Root =
  typeof remarkParse extends Plugin<Parameters<typeof remarkParse>, string, infer Tree> ? Tree : never;

// A final line containing only the start of a closing fence is ambiguous until
// another chunk arrives. Hide it in the live rendering; never edit the source.
export const markdownStreamingFence: Plugin<[], Root> = function markdownStreamingFence() {
  return (root, file) => {
    let node: Root | Root["children"][number] | undefined = root;
    while (node !== undefined && "children" in node) node = node.children.at(-1);
    if (node?.type !== "code") return;
    const source = String(file);
    const start = node.position?.start.offset;
    if (start === undefined || node.position?.end.offset !== source.length) return;
    node.value = withoutPartialFence(source, start, node.value);
  };
};

function withoutPartialFence(source: string, start: number, code: string): string {
  const marker = source[start];
  if (marker !== "`" && marker !== "~") return code;
  let size = 0;
  while (source[start + size] === marker) size++;
  const lineStart = code.lastIndexOf("\n") + 1;
  const partial = code.slice(lineStart);
  if (partial.length === 0 || partial.length >= size) return code;
  if (!Array.from(partial).every((char) => char === marker)) return code;
  // A completed fence can follow a real code line containing these markers.
  if (!source.endsWith(partial) || source.at(-partial.length - 1) === marker) return code;
  return code.slice(0, Math.max(0, lineStart - 1));
}
