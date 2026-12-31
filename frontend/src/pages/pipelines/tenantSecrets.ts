// The rules of the Secrets tab. They import no React, so each rule has a test
// with no render.
import type { SecretsEngineState, TenantSecretStatus, TenantSecretsView } from "../../types";
import { plural } from "../../lib/plural";

/** BAD_REFERENCE_TEXT is the text of a declaration that the engine settings do not accept. */
export const BAD_REFERENCE_TEXT =
  "The secrets engine does not accept this reference. Check the engine, the role, and the path.";

/** ENGINE_LABELS names each engine state that has a badge. The state "ready" has none. */
export const ENGINE_LABELS: Record<Exclude<SecretsEngineState, "ready">, string> = {
  locked: "Engine locked",
  not_ready: "Engine not ready",
  off: "No engine",
  no_answer: "No answer",
};

/** engineText is the one sentence of an engine state. */
export function engineText(view: Pick<TenantSecretsView, "engine" | "cluster">): string {
  switch (view.engine) {
    case "ready":
      return "The secrets engine is ready.";
    case "locked":
      return "The secrets engine is locked. An administrator must unlock it.";
    case "off":
      return `The cluster ${view.cluster} has no secrets engine.`;
    case "no_answer":
      return `The cluster ${view.cluster} does not answer.`;
    default:
      return "The secrets engine is not ready. An administrator must check it.";
  }
}

/**
 * engineHasProblem answers true for a state that a person must act on. The state
 * "off" is a choice of the administrator of the member cluster, so it is none.
 */
export function engineHasProblem(engine: SecretsEngineState): boolean {
  return engine !== "ready" && engine !== "off";
}

/**
 * credentialsKnown answers false for an empty list that says nothing about the
 * tenant. A member cluster with the feature off, or with no answer, gives such a
 * list. A member with the feature on and no engine object answers "off" with its
 * declarations.
 */
export function credentialsKnown(view: Pick<TenantSecretsView, "engine" | "credentials">): boolean {
  return view.credentials.length > 0 || (view.engine !== "off" && view.engine !== "no_answer");
}

/**
 * hasBadReference answers true when the engine settings do not accept the
 * reference. Only the state "ready" shows that the check ran. With no engine object,
 * or with settings that do not open, the answer says false for each reference, so
 * the engine is the problem and not the reference.
 */
export function hasBadReference(view: Pick<TenantSecretsView, "engine">, c: TenantSecretStatus): boolean {
  return !c.referenceValid && view.engine === "ready";
}

/**
 * isRefused answers true when the newest event of a credential is a refusal. A
 * later use shows that the engine gives the credential again, so the older refusal
 * is a detail and no problem.
 */
export function isRefused(c: TenantSecretStatus): boolean {
  if (!c.lastRefusal) return false;
  return !c.lastUse || Date.parse(c.lastRefusal.at) >= Date.parse(c.lastUse.at);
}

export interface SecretGroups {
  /** The credentials with a problem: the refused ones first, then the bad references. */
  problems: TenantSecretStatus[];
  healthy: TenantSecretStatus[];
  /** The number of problems of the view. The engine counts as one. */
  count: number;
  /** The kinds of problems of the credentials, such as "1 refused, 2 references not valid". Empty with none. */
  summary: string;
}

/** groupSecrets puts the credentials with a problem first. Each group keeps the order of the declarations. */
export function groupSecrets(view: TenantSecretsView): SecretGroups {
  const refused = view.credentials.filter(isRefused);
  const badReference = view.credentials.filter((c) => hasBadReference(view, c));
  const problems = [...refused, ...badReference.filter((c) => !isRefused(c))];
  return {
    problems,
    healthy: view.credentials.filter((c) => !problems.includes(c)),
    count: problems.length + (engineHasProblem(view.engine) ? 1 : 0),
    summary: [
      refused.length > 0 && `${refused.length} refused`,
      badReference.length > 0 && plural(badReference.length, "reference not valid", "references not valid"),
    ].filter(Boolean).join(", "),
  };
}
