import { defaultWebEnvironment } from "@hotbed/core/api";
import { fetchAuthMeWith } from "@hotbed/core/lib/auth";

export * from "@hotbed/core/lib/auth";

export function fetchAuthMe() {
  return fetchAuthMeWith(defaultWebEnvironment.http);
}

export function signOut(): void {
  void defaultWebEnvironment.signOut();
}
