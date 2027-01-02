import {
  decode,
  decodeEnvelope,
  encode,
  encodeEnvelope,
  operationName,
  validateResultErrorDetail,
  type DescMethod,
  type MessageShape,
  type MessageValidType,
} from "@app/server-api-contract";
import { ConnectionService } from "@app/server-api-contract/gen/kent/api/connection/connection_pb";
import type { Result, TransportFailure } from "@app/server-api-contract/gen/kent/api/shared/foundation_pb";

import { InvalidResponseError, RequestTransportError, TransportError } from "./errors";

type DecodedDescriptorResponse = Readonly<
  | { kind: "result"; correlation: string; result: Result }
  | { kind: "transport_failure"; correlation: string; failure: TransportFailure }
>;

export type DescriptorResponse =
  DecodedDescriptorResponse | Readonly<{ kind: "malformed_reply"; correlation: string; cause: unknown }>;

export function encodeDescriptorCall<Method extends DescMethod>(
  method: Method,
  request: MessageShape<Method["input"]>,
  correlation: string,
): Readonly<{ operation: string; bytes: Uint8Array }> {
  const operation = operationName(method);
  if (method.methodKind !== "unary") {
    throw new TransportError(`${operation} is not a unary operation.`);
  }
  const payload = encode(method.input, request);
  return {
    operation,
    bytes: encodeEnvelope({
      frame: {
        case: "call",
        value: {
          operation,
          correlation,
          payload,
        },
      },
    }),
  };
}

export function decodeDescriptorResponse(bytes: Uint8Array): DecodedDescriptorResponse {
  return descriptorResponseFromEnvelope(decodeEnvelope(bytes));
}

export function descriptorResponseFromEnvelope(
  envelope: ReturnType<typeof decodeEnvelope>,
): DecodedDescriptorResponse {
  switch (envelope.frame.case) {
    case "result": {
      const correlation = envelope.frame.value.correlation;
      if (correlation === undefined) {
        throw new TransportError("Binary result correlation is required.");
      }
      return { kind: "result", correlation, result: envelope.frame.value };
    }
    case "transportFailure": {
      const correlation = envelope.frame.value.correlation;
      if (correlation === undefined) {
        throw new TransportError("Binary transport failure correlation is required.");
      }
      return { kind: "transport_failure", correlation, failure: envelope.frame.value };
    }
    case "call":
    case "notificationEvent":
    case undefined:
      throw new TransportError("Expected a server reply or a transport failure.");
  }
}

export function completeDescriptorResponse<Method extends DescMethod>(
  method: Method,
  expectedCorrelation: string,
  response: DescriptorResponse,
): MessageValidType<Method["output"]> {
  const operation = operationName(method);
  if (response.correlation !== expectedCorrelation) {
    throw new TransportError(`${operation} response correlation does not match its request.`);
  }
  const phase = method.parent === ConnectionService ? "connection_setup" : "request";
  if (response.kind === "malformed_reply") {
    throw new InvalidResponseError(phase, `Kent could not read the server reply to ${operation}.`, {
      cause: response.cause,
    });
  }
  if (response.kind === "transport_failure") {
    throw new RequestTransportError(
      phase === "connection_setup" ? "connection_setup_rejection" : "peer_rejection",
      `${operation} failed at the binary transport boundary with code ${response.failure.code.toString()}.`,
    );
  }
  if (response.result.operation !== operation) {
    throw new InvalidResponseError(
      phase,
      `Kent requested ${operation}, but the server replied to ${response.result.operation}. Kent discarded the reply.`,
      { reason: "wrong_operation" },
    );
  }
  if (response.result.payload === undefined) {
    throw new InvalidResponseError(phase, `${operation} result payload is required.`);
  }
  try {
    const result = decode<Method["output"]>(method.output, response.result.payload);
    validateResultErrorDetail(method.output, result);
    return result;
  } catch (cause) {
    throw new InvalidResponseError(phase, `${operation} response did not match GUI contract.`, { cause });
  }
}

export function binaryFrameBytes(data: unknown): Uint8Array | undefined {
  if (data instanceof ArrayBuffer) {
    return new Uint8Array(data);
  }
  if (ArrayBuffer.isView(data)) {
    return new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
  }
  return undefined;
}

export function binaryFramePayload(bytes: Uint8Array): ArrayBuffer {
  const payload = new ArrayBuffer(bytes.byteLength);
  new Uint8Array(payload).set(bytes);
  return payload;
}
