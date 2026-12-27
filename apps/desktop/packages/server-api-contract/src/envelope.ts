import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { type Envelope, EnvelopeSchema } from "./gen/kent/api/shared/foundation_pb.js";
import { decode, decodeUnvalidated, encode } from "./message.js";

export function decodeEnvelope(bytes: Uint8Array): Envelope {
  return decode(EnvelopeSchema, bytes);
}

export function decodeEnvelopeCorrelation(
  bytes: Uint8Array,
): Readonly<{ correlation: string; frame: "call" | "result" | "transportFailure" }> | undefined {
  let envelope: Envelope;
  try {
    envelope = decodeUnvalidated(EnvelopeSchema, bytes);
  } catch {
    return undefined;
  }
  const frame = envelope.frame;
  if (frame.case !== "call" && frame.case !== "result" && frame.case !== "transportFailure") return undefined;
  const correlation = frame.value.correlation;
  return correlation === undefined || correlation.trim().length === 0
    ? undefined
    : { correlation, frame: frame.case };
}

export function encodeEnvelope(envelope: MessageInitShape<typeof EnvelopeSchema>): Uint8Array {
  return encode(EnvelopeSchema, create(EnvelopeSchema, envelope));
}
