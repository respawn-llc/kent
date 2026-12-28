import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { type Envelope, EnvelopeSchema } from "./gen/kent/api/shared/foundation_pb.js";
import { decodeUnvalidated, encode, validate } from "./message.js";

export class CorrelatedEnvelopeError extends Error {
  constructor(
    readonly frame: "call" | "reply",
    readonly correlation: string,
    readonly validationError: Error,
  ) {
    super(validationError.message, { cause: validationError });
    this.name = "CorrelatedEnvelopeError";
  }
}

export function decodeEnvelope(bytes: Uint8Array): Envelope {
  const envelope = decodeUnvalidated(EnvelopeSchema, bytes);
  try {
    return validate(EnvelopeSchema, envelope);
  } catch (error) {
    const frame = envelope.frame;
    if (
      error instanceof Error &&
      (frame.case === "call" || frame.case === "result" || frame.case === "transportFailure")
    ) {
      const correlation = frame.value.correlation;
      if (correlation !== undefined && correlation.trim().length > 0) {
        throw new CorrelatedEnvelopeError(frame.case === "call" ? "call" : "reply", correlation, error);
      }
    }
    throw error;
  }
}

export function encodeEnvelope(envelope: MessageInitShape<typeof EnvelopeSchema>): Uint8Array {
  return encode(EnvelopeSchema, create(EnvelopeSchema, envelope));
}
