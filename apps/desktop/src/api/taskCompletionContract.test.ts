import { describe, expect, it } from "bun:test";
import { create, validate } from "@app/server-api-contract";
import {
  CompleteRequestSchema,
  CompleteActorKind,
  MoveRequestSchema,
} from "@app/server-api-contract/gen/kent/api/workflow_task/lifecycle_pb";

describe("Task completion commentary", () => {
  it("limits UTF-8 bytes rather than UTF-16 units", () => {
    for (const overflow of [false, true]) {
      const request = create(CompleteRequestSchema, {
        taskId: "00000000-0000-4000-8000-000000000001",
        actorKind: CompleteActorKind.USER,
        force: true,
        commentary: "é".repeat(32768) + (overflow ? "x" : ""),
      });
      if (overflow) {
        expect(() => validate(CompleteRequestSchema, request)).toThrow();
      } else {
        expect(() => validate(CompleteRequestSchema, request)).not.toThrow();
      }
    }
  });
});

describe("Task move commentary", () => {
  it("limits raw UTF-8 bytes before trimming", () => {
    for (const overflow of [false, true]) {
      const request = create(MoveRequestSchema, {
        taskId: "00000000-0000-4000-8000-000000000001",
        targetNodeId: "node-1",
        commentary: "é".repeat(32768) + (overflow ? " " : ""),
      });
      if (overflow) {
        expect(() => validate(MoveRequestSchema, request)).toThrow();
      } else {
        expect(() => validate(MoveRequestSchema, request)).not.toThrow();
      }
    }
  });
});
