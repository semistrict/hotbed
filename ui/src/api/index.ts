import { defaultWebEnvironment } from "@hotbed/core/api";

export const clients = defaultWebEnvironment.clients;
export const { outputBytes, traceCommand, sampleCommand, getCommandDiagnostics } = defaultWebEnvironment.streams;

export * from "@hotbed/core/api";
