import { describe, expect, it } from "bun:test";
import { create, decode, validate, ValidationError } from "@app/server-api-contract";
import { toBinary } from "@bufbuild/protobuf";
import { SessionAttachmentSchema } from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import { ConnectionReplacementSchema } from "@app/server-api-contract/gen/kent/api/chat_settings/chat_settings_pb";
import {
  AuthMethod,
  ConnectionDefinitionSchema,
  BootstrapCompletionSchema,
  BootstrapStatusSchema,
  DeviceBootstrapContinuationSchema,
  ConnectionFactsSchema,
  ConnectionFailureDetailsSchema,
  ConnectionFailureReason,
  ConnectionProtocol,
  ConnectionReferenceEditSchema,
  ConnectionSelectionSchema,
  ConnectionTargetSchema,
  ConfigureConnectionRequestSchema,
  GetStatusResultSchema,
  ProviderSelectionSchema,
  ProviderKind,
  StatusFactsSchema,
} from "@app/server-api-contract/gen/kent/api/auth/auth_pb";

it("rejects sign-in polling intervals that overflow a duration", () => {
  for (const pollIntervalSeconds of [9223372036n, 9223372037n]) {
    const continuation = create(DeviceBootstrapContinuationSchema, {
      code: "device-code",
      userCode: "user-code",
      pollIntervalSeconds,
    });
    const check = () => validate(DeviceBootstrapContinuationSchema, continuation);
    if (pollIntervalSeconds === 9223372036n) {
      expect(check).not.toThrow();
    } else {
      expect(check).toThrow();
    }
  }
});

it("requires both the Connection identity and auth method in decoded known Auth Status", () => {
  const check = (
    identityCase: "connectionId" | "sessionConnectionId" | undefined,
    explicitNoAuth: boolean,
  ) => {
    const result = create(GetStatusResultSchema, {
      outcome: {
        case: "success",
        value: {
          resolution: {
            resolution: {
              case: "known",
              value: {
                connectionIdentity:
                  identityCase === undefined ? { case: undefined } : { case: identityCase, value: "openai" },
                provider: { kind: ProviderKind.OPENAI, identifier: "openai" },
                methodFacts: explicitNoAuth ? { case: "noAuth", value: {} } : { case: undefined },
              },
            },
          },
          subscription: { applicable: false },
        },
      },
    });
    return decode(GetStatusResultSchema, toBinary(GetStatusResultSchema, result));
  };
  expect(() => check("connectionId", false)).toThrow(ValidationError);
  expect(() => check(undefined, true)).toThrow(ValidationError);
  expect(() => check("connectionId", true)).not.toThrow();
  expect(() => check("sessionConnectionId", true)).not.toThrow();
});

describe("Session attachment capabilities", () => {
  it("requires nonblank Project identity without trimming substantive IDs", () => {
    for (const projectId of ["project-1", " project-1 ", "", " \t", "\u0085"]) {
      const attachment = create(SessionAttachmentSchema, {
        projectId,
        workspaceId: "workspace-1",
        workspaceRoot: "/workspace",
        sessionId: "00000000-0000-4000-8000-000000000001",
        reattachCapability: "signed-capability",
      });
      const check = () => validate(SessionAttachmentSchema, attachment);
      if (projectId === "project-1" || projectId === " project-1 ") {
        expect(check).not.toThrow();
      } else {
        expect(check).toThrow();
      }
    }
  });

  it("accepts nonempty capabilities without surrounding whitespace", () => {
    for (const capability of [
      "signed-capability",
      "",
      " signed-capability",
      "signed-capability\t",
      "\u0085signed-capability",
      " \t",
    ]) {
      const attachment = create(SessionAttachmentSchema, {
        projectId: "project-1",
        workspaceId: "workspace-1",
        workspaceRoot: "/workspace",
        sessionId: "00000000-0000-4000-8000-000000000001",
        reattachCapability: capability,
      });
      const check = () => validate(SessionAttachmentSchema, attachment);
      if (capability === "signed-capability") {
        expect(check).not.toThrow();
      } else {
        expect(check).toThrow();
      }
    }
  });
});

describe("Connection Selection identities", () => {
  it("requires Connection IDs in Chat Settings replacements", () => {
    for (const id of ["openai", "local-2_api", "", "Bad", " padded ", "bad/name", "\uFEFF"]) {
      for (const field of ["previous", "current"] as const) {
        const replacement = create(ConnectionReplacementSchema, {
          previous: "openai",
          current: "local",
          [field]: id,
        });
        const check = () => validate(ConnectionReplacementSchema, replacement);
        if (id === "openai" || id === "local-2_api") {
          expect(check).not.toThrow();
        } else {
          expect(check).toThrow();
        }
      }
    }
  });

  it("requires the same alphabet in Connection outputs", () => {
    for (const id of ["openai", "local-2_api", "", "Bad", " padded ", "bad/name", "é"]) {
      const checks = [
        () =>
          validate(
            BootstrapStatusSchema,
            create(BootstrapStatusSchema, { connectionId: id, method: AuthMethod.NONE }),
          ),
        () =>
          validate(
            BootstrapCompletionSchema,
            create(BootstrapCompletionSchema, { connectionId: id, method: AuthMethod.NONE }),
          ),
        () =>
          validate(
            ConnectionFactsSchema,
            create(ConnectionFactsSchema, {
              connectionId: id,
              method: AuthMethod.NONE,
            }),
          ),
        () =>
          validate(
            ConnectionFailureDetailsSchema,
            create(ConnectionFailureDetailsSchema, {
              connectionId: id,
              reason: ConnectionFailureReason.NOT_FOUND,
            }),
          ),
        () =>
          validate(
            StatusFactsSchema,
            create(StatusFactsSchema, {
              connectionIdentity: { case: "connectionId", value: id },
              provider: { kind: ProviderKind.OPENAI, identifier: "openai" },
              methodFacts: { case: "noAuth", value: {} },
            }),
          ),
        () =>
          validate(
            StatusFactsSchema,
            create(StatusFactsSchema, {
              connectionIdentity: { case: "sessionConnectionId", value: id },
              provider: { kind: ProviderKind.OPENAI, identifier: "openai" },
              methodFacts: { case: "noAuth", value: {} },
            }),
          ),
      ];
      for (const check of checks) {
        if (id === "openai" || id === "local-2_api") {
          expect(check).not.toThrow();
        } else {
          expect(check).toThrow();
        }
      }
    }
  });

  it("accepts the configured Connection ID alphabet", () => {
    for (const id of ["openai", "local-2_api", "Bad", " padded ", "bad/name", "é"]) {
      const selection = create(ConnectionSelectionSchema, { ids: [id] });
      if (id === "openai" || id === "local-2_api") {
        expect(() => validate(ConnectionSelectionSchema, selection)).not.toThrow();
      } else {
        expect(() => validate(ConnectionSelectionSchema, selection)).toThrow();
      }
    }
  });

  it("requires the same alphabet for Connection request identities", () => {
    for (const id of ["openai", "local-2_api", "Bad", " padded ", "bad/name", "é"]) {
      const checks = [
        () =>
          validate(
            ConnectionDefinitionSchema,
            create(ConnectionDefinitionSchema, {
              id,
              protocol: ConnectionProtocol.CHATGPT,
            }),
          ),
        () =>
          validate(
            ConnectionTargetSchema,
            create(ConnectionTargetSchema, {
              target: { case: "connectionId", value: id },
            }),
          ),
        () => validate(ProviderSelectionSchema, create(ProviderSelectionSchema, { connectionId: id })),
        () =>
          validate(
            ConnectionReferenceEditSchema,
            create(ConnectionReferenceEditSchema, {
              connectionId: id,
              environmentVariable: "API_KEY",
            }),
          ),
        () =>
          validate(
            ConfigureConnectionRequestSchema,
            create(ConfigureConnectionRequestSchema, {
              change: { case: "defaultConnectionId", value: id },
            }),
          ),
      ];
      for (const check of checks) {
        if (id === "openai" || id === "local-2_api") {
          expect(check).not.toThrow();
        } else {
          expect(check).toThrow();
        }
      }
    }
  });
});
