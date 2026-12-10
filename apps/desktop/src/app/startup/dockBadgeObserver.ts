import type { NativeBridge } from "@app/native-bridge";
import { countAttentionTasks, createRpcTransport, type RpcTransport } from "@/api/composition";
import { createGuiLogger } from "../logging";

interface Binding {
  endpoint: string;
  lifetime: AbortController;
  transport: RpcTransport;
  latestSuccess: number | null;
}

export function startDockBadgeObserver(nativeBridge: NativeBridge): () => void {
  const applyDockBadge = nativeBridge.app.applyDockBadge;
  if (applyDockBadge === null) return () => undefined;

  const logger = createGuiLogger(nativeBridge);
  let binding: Binding | null = null;
  let disposed = false;
  let nextCheck = 0;
  let latestContext: number | null = null;

  function selectBinding(endpoint: string): Binding {
    if (binding?.endpoint !== endpoint) {
      binding?.lifetime.abort();
      const lifetime = new AbortController();
      binding = {
        endpoint,
        lifetime,
        transport: createRpcTransport(
          endpoint,
          (error) => {
            void logger.append("error", "Invalid Dock badge response.", { error: String(error) });
          },
          undefined,
          lifetime.signal,
        ),
        latestSuccess: null,
      };
    }
    return binding;
  }

  const check = async (): Promise<void> => {
    const sequence = ++nextCheck;
    let endpoint: string;
    try {
      endpoint = (await nativeBridge.app.resolveContext()).serverEndpoint;
    } catch {
      return;
    }
    if (disposed || (latestContext !== null && sequence < latestContext)) return;
    latestContext = sequence;
    const selected = selectBinding(endpoint);
    let count: number;
    try {
      count = await countAttentionTasks(selected.transport);
    } catch {
      // A failed independent read never changes the last known badge.
      return;
    }
    if (
      selected.lifetime.signal.aborted ||
      (selected.latestSuccess !== null && sequence < selected.latestSuccess)
    )
      return;
    selected.latestSuccess = sequence;
    try {
      await applyDockBadge(endpoint, count);
    } catch (error) {
      await logger.append("error", "Dock badge write failed.", { error: String(error) });
    }
  };

  void check();
  const timer = setInterval(() => {
    void check();
  }, 5_000);
  return () => {
    disposed = true;
    clearInterval(timer);
    binding?.lifetime.abort();
    binding = null;
  };
}
