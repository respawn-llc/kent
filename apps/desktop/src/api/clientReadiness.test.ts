import { expect, it } from "bun:test";
import { toBinary } from "@bufbuild/protobuf";
import { create, operationName } from "@app/server-api-contract";
import { ReadinessSeverity, ServerService } from "@app/server-api-contract/gen/kent/api/server/server_pb";
import { ResultSchema } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";
import { FakeRpcTransport, unexpectedProjectOverflow } from "@/test-support/api";
import { ApiClient } from "./client";
import { completeDescriptorResponse } from "./descriptorRpc";
import { ContractError } from "./errors";
import { protocolVersion } from "./rpcSocket";

it("keeps readiness facts used by startup and configuration views", async () => {
  const method = ServerService.method.getReadiness;
  const transport = new FakeRpcTransport([
    {
      descriptor: method,
      result: create(method.output, {
        outcome: {
          case: "success",
          value: {
            readiness: {
              globalConfigPath: "/kent/config.toml",
              ready: false,
              protocolVersion,
              subagentRoles: [{ name: "default" }, { name: "coder" }],
              causes: [
                {
                  code: "unauthenticated",
                  severity: ReadinessSeverity.ERROR,
                  summary: "Authentication is required.",
                  nextAction: "Sign in to continue.",
                  diagnosticId: "auth-readiness",
                },
              ],
            },
          },
        },
      }),
    },
  ]);

  const readiness = await new ApiClient(transport, unexpectedProjectOverflow).getReadiness();

  expect(readiness).toMatchObject({
    ready: false,
    globalConfigPath: "/kent/config.toml",
    protocolVersion,
    subagentRoles: [{ name: "default" }, { name: "coder" }],
    causes: [{ summary: "Authentication is required.", nextAction: "Sign in to continue." }],
  });
});

it("rejects an unspecified readiness severity at the generated response boundary", () => {
  const method = ServerService.method.getReadiness;
  const response = create(method.output, {
    outcome: {
      case: "success",
      value: {
        readiness: {
          ready: false,
          protocolVersion,
          causes: [{ code: "unauthenticated", severity: ReadinessSeverity.UNSPECIFIED }],
        },
      },
    },
  });
  const payload = toBinary(method.output, response);

  expect(() =>
    completeDescriptorResponse(method, "readiness", {
      kind: "result",
      correlation: "readiness",
      result: create(ResultSchema, { operation: operationName(method), payload }),
    }),
  ).toThrow(ContractError);
});
