export type WorkerSetupOS = "linux" | "macos";

/** Builds the one-liner that bootstraps a fresh host as a self-upgrading hotbed worker with a join token. */
export function workerSetupCommand(
  origin: string,
  token: string,
  opts?: { os?: WorkerSetupOS; formatUnusedDisks?: boolean },
): string {
  const base = origin.trim().replace(/\/+$/, "");
  const os = opts?.os ?? "linux";
  const pipe = os === "macos" ? "bash" : "sudo bash";
  const extra = os === "linux" && opts?.formatUnusedDisks ? " --format-unused-disks" : "";
  return `curl -fsSL ${base}/worker-setup.sh | ${pipe} -s -- --token ${token}${extra}`;
}
