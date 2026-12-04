// splitBootMessage splits a JenkinsBootFailed message. The operator writes the
// failure line of the last boot on the first line, when the previous container
// log holds one. It writes the container state on the next line.
export function splitBootMessage(message?: string): { cause?: string; state: string } {
  const text = message ?? "";
  const at = text.indexOf("\n");
  if (at < 0) return { state: text };
  return { cause: text.slice(0, at).trim(), state: text.slice(at + 1).trim() };
}
