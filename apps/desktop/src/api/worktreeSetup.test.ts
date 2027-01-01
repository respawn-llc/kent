import { describe, expect, it } from "bun:test";
import { StreamFailureCode } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";
import { unexpectedProjectOverflow } from "@/test-support/api";
import { FakeRpcTransport } from "@/test-support/api";
import { create } from "@app/server-api-contract";
import {
  SetupCompletionSchema,
  SetupEventSchema,
  SetupFailureCauseSchema,
  SetupRetryReadiness,
  SetupRecoveryDisposition,
  SetupService,
  SetupStartResultSchema,
  type SetupEvent,
} from "@app/server-api-contract/gen/kent/api/worktree/worktree_pb";

import { ApiClient } from "./client";
import { SetupOperationID } from "./setupOperationID";
const setupIDWire = "123e4567-e89b-42d3-a456-426614174000";
const setupID = SetupOperationID.fromProto(setupIDWire);
const startedSetupEvent = create(SetupEventSchema, {
  setupOperationId: setupIDWire,
  phase: {
    case: "started",
    value: {
      sourceWorkspaceRoot: "/source",
      worktreeRoot: "/worktree",
      scriptPath: "/setup.sh",
    },
  },
});
const completedSetupEvent = create(SetupEventSchema, {
  setupOperationId: setupIDWire,
  phase: { case: "completed", value: {} },
});
const failedSetupEvent = create(SetupEventSchema, {
  setupOperationId: setupIDWire,
  phase: {
    case: "failed",
    value: {
      recoveryDisposition: SetupRecoveryDisposition.RETRY_EXISTING,
      retryReadiness: SetupRetryReadiness.WORKTREE_SETUP_NON_RETRYABLE,
      cause: create(SetupFailureCauseSchema, {
        cause: { case: "canceled", value: {} },
      }),
      diagnostic: "setup failed",
    },
  },
});

describe("worktree setup API", () => {
  it("subscribes to typed worktree setup events and rejects malformed setup ids", () => {
    const transport = successfulTransport();
    const client = new ApiClient(transport, unexpectedProjectOverflow);
    const events: SetupEvent[] = [];
    const errors: Error[] = [];

    client.subscribeWorktreeSetup(setupID, {
      onEvent(event) {
        events.push(event);
      },
      onComplete() {
        return;
      },
      onError(error) {
        errors.push(error);
      },
    });
    transport.openDescriptor(SetupService.method.subscribe);
    transport.emitDescriptor(SetupService.method.subscribe, SetupService.method.event, startedSetupEvent);

    expect(transport.descriptorSubscriptionStarts).toContainEqual({
      descriptor: SetupService.method.subscribe,
      request: create(SetupService.method.subscribe.input, {
        setupOperationId: setupID.toJSONValue(),
      }),
    });
    expect(events).toEqual([startedSetupEvent]);
    expect(errors).toEqual([]);
  });

  it("forwards one terminal outcome or error and closes once", () => {
    for (const terminal of [completedSetupEvent, failedSetupEvent]) {
      const transport = successfulTransport();
      const observed = observe(new ApiClient(transport, unexpectedProjectOverflow));
      transport.openDescriptor(SetupService.method.subscribe);
      transport.emitDescriptor(SetupService.method.subscribe, SetupService.method.event, startedSetupEvent);
      transport.emitDescriptor(SetupService.method.subscribe, SetupService.method.event, terminal);
      transport.completeDescriptor(
        SetupService.method.subscribe,
        SetupService.method.complete,
        create(SetupCompletionSchema),
      );
      transport.failDescriptor(SetupService.method.subscribe, new Error("late"));
      expect(observed.events.map(({ phase }) => phase.case)).toEqual(["started", terminal.phase.case]);
      expect(observed.completions).toEqual(["complete"]);
      expect(observed.errors).toEqual([]);
      expect(transport.descriptorSubscriptions).toEqual([]);
    }
    for (const trigger of [
      (transport: FakeRpcTransport) => {
        transport.emitDescriptorBytes(SetupService.method.subscribe, new Uint8Array([0xff]));
      },
      (transport: FakeRpcTransport) => {
        transport.failDescriptor(SetupService.method.subscribe, new Error("connection"));
      },
      (transport: FakeRpcTransport) => {
        transport.completeDescriptor(
          SetupService.method.subscribe,
          SetupService.method.complete,
          create(SetupCompletionSchema, { code: StreamFailureCode.INTERNAL_FAILURE, diagnostic: "conflict" }),
        );
        transport.failDescriptor(SetupService.method.subscribe, new Error("subscription failed"));
      },
    ]) {
      const transport = successfulTransport();
      const observed = observe(new ApiClient(transport, unexpectedProjectOverflow));
      transport.openDescriptor(SetupService.method.subscribe);
      trigger(transport);
      transport.failDescriptor(SetupService.method.subscribe, new Error("late"));
      expect(observed.completions).toEqual([]);
      expect(observed.errors).toHaveLength(1);
      expect(transport.descriptorSubscriptions).toEqual([]);
    }
  });
});

function setupSubscriptionRoute() {
  return {
    subscriptionDescriptor: SetupService.method.subscribe,
    startResult: create(SetupStartResultSchema, {
      outcome: { case: "success", value: {} },
    }),
  } as const;
}

function successfulTransport(): FakeRpcTransport {
  return new FakeRpcTransport([setupSubscriptionRoute()]);
}

function observe(client: ApiClient) {
  const events: SetupEvent[] = [];
  const completions: string[] = [];
  const errors: Error[] = [];
  client.subscribeWorktreeSetup(setupID, {
    onEvent: (event) => {
      events.push(event);
    },
    onComplete: () => {
      completions.push("complete");
    },
    onError: (error) => {
      errors.push(error);
    },
  });
  return { events, completions, errors };
}
