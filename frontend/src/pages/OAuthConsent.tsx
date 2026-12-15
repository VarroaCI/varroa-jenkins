import { useEffect, useRef, useState, type ReactNode } from "react";
import { useSearchParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { approveOAuthRequest, denyOAuthRequest, getOAuthRequest } from "../api/client";
import { ApiError } from "../hooks/useApi";
import type { OAuthRequest, OAuthScope } from "../types";
import { AlertMark, BrandMark, CheckMark, InfoMark, KeysPageText, WarnMark } from "./OAuthParts";
import { FRAMED_TEXT, isFramed } from "./oauthFrame";
import styles from "./OAuthConsent.module.css";

/**
 * PRESELECTED_SCOPE is the choice that the page selects first when the
 * ceiling of the request is mcp:write.
 */
export const PRESELECTED_SCOPE: OAuthScope = "mcp:read";

/** CALLBACK_PREFIX starts each next value that the page follows. */
export const CALLBACK_PREFIX = "/api/v1/oauth/authorize/";

/** CONSENT_TEXT holds the fixed texts of the consent page. */
export const CONSENT_TEXT = {
  loading: "Loading the sign-in request…",
  sending: "Sending you back to the app…",
  expired: "This sign-in request expired. Start the sign-in again in the app.",
  complete: "This sign-in request is complete. Return to the app.",
  wrong_browser: "This sign-in request started in another browser. Start the sign-in again in the app, in this browser.",
  wrong_account: "Another account opened this sign-in request. Start the sign-in again in the app.",
  no_user_object: "Varroa has no user record for your account. Sign out, sign in again, and start the sign-in again in the app.",
  session_stale: "Your sign-in does not match your account. Sign out, sign in again, and start the sign-in again in the app.",
  grant_limit: "You have 50 connected apps. Revoke one on the API keys page, then try again.",
  failed: "The request failed.",
  signedInAs: "Signed in as",
  sendsBackTo: "After you allow it, Varroa sends you back to",
  loopback: "This app runs on your computer. Allow it only if you started this sign-in in an app on this computer.",
  readOnlyAsked: "The app asked for read access only.",
  roles: "Your roles still limit each call. Revoke the access at any time on the API keys page.",
  badgeMetadataDocument: "Verified domain: ",
  badgeStatic: "Configured by your administrator",
  badgeDynamic: "Unverified: the app named itself",
  framed: FRAMED_TEXT,
} as const;

/** CHOICES holds the label and the hint of each access choice. */
const CHOICES: Record<OAuthScope, { label: string; hint: string }> = {
  "mcp:write": {
    label: "Read and change",
    hint: "The app can call each Varroa tool that your roles allow.",
  },
  "mcp:read": {
    label: "Read only",
    hint: "The app can only read. Tools that change something stay hidden.",
  },
};

/** Notice is a state of the page that shows one fixed text and no form. */
type Notice =
  | "expired"
  | "complete"
  | "wrong_browser"
  | "wrong_account"
  | "no_user_object"
  | "session_stale"
  | "grant_limit"
  | "failed"
  | "framed";

const CODE_NOTICES: ReadonlySet<string> = new Set([
  "wrong_browser",
  "wrong_account",
  "no_user_object",
  "session_stale",
  "grant_limit",
]);

/** noticeOfError maps a failed read or decision to the notice it shows. */
function noticeOfError(e: unknown): Notice {
  if (e instanceof ApiError) {
    if (e.status === 404) return "expired";
    if ((e.status === 403 || e.status === 409) && CODE_NOTICES.has(e.code)) return e.code as Notice;
  }
  return "failed";
}

/**
 * decided reports a request that holds a decision and waits for its callback.
 * The page then goes to the callback, as after its own decision: a navigation
 * that failed after the decision must not leave the app waiting.
 */
function decided(req: OAuthRequest | undefined): boolean {
  return req?.state === "approved" || req?.state === "denied";
}

/** noticeOfState maps a request that is not pending or decided to the notice it shows. */
function noticeOfState(req: OAuthRequest): Notice | null {
  switch (req.state) {
    case "pending":
    case "approved":
    case "denied":
      return null;
    case "expired":
      return "expired";
    default:
      return "complete";
  }
}

function Frame({ children }: { children: ReactNode }) {
  return (
    <div className={styles.wrap}>
      <div className={styles.brand}>
        <BrandMark />
        <span>Varroa</span>
      </div>
      <main className={styles.card}>{children}</main>
    </div>
  );
}

function Progress({ text }: { text: string }) {
  return (
    <Frame>
      <h1 className={styles.title}>Sign-in request</h1>
      <div className={styles.progress} role="status">
        <span className={styles.spinner} aria-hidden="true" />
        <p>{text}</p>
      </div>
    </Frame>
  );
}

function NoticeCard({ notice, onRetry }: { notice: Notice; onRetry: () => void }) {
  return (
    <Frame>
      <h1 className={styles.title}>Sign-in request</h1>
      <div className={styles.alert} role="alert">
        <AlertMark />
        <p>
          <KeysPageText text={CONSENT_TEXT[notice]} />
        </p>
      </div>
      {notice === "failed" && (
        <div className={styles.retry}>
          <button type="button" className={styles.btn} onClick={onRetry}>
            Try again
          </button>
        </div>
      )}
    </Frame>
  );
}

function ClientBadge({ client }: { client: OAuthRequest["client"] }) {
  switch (client.kind) {
    case "metadataDocument":
      return (
        <span className={`${styles.badge} ${styles.badgeVerified}`}>
          <CheckMark />
          {CONSENT_TEXT.badgeMetadataDocument}
          {client.idHost}
        </span>
      );
    case "static":
      return (
        <span className={`${styles.badge} ${styles.badgeStatic}`}>
          <InfoMark />
          {CONSENT_TEXT.badgeStatic}
        </span>
      );
    default:
      return (
        <span className={`${styles.badge} ${styles.badgeDynamic}`}>
          <WarnMark />
          {CONSENT_TEXT.badgeDynamic}
        </span>
      );
  }
}

/**
 * OAuthConsent is the consent page of an MCP OAuth sign-in. It reads the
 * request, shows the client and the access choices, and sends the decision.
 * After a decision it follows only a next value under CALLBACK_PREFIX. A
 * request that holds a decision when the page reads it goes to its callback.
 */
export default function OAuthConsent() {
  const [params] = useSearchParams();
  const id = params.get("request") ?? "";
  // A framed page reads no request: the framed check comes before the first read.
  const framed = isFramed();
  const read = useQuery({
    queryKey: ["oauth-request", id],
    queryFn: () => getOAuthRequest(id),
    enabled: id !== "" && !framed,
    retry: false,
    refetchOnWindowFocus: false,
    staleTime: Infinity,
    gcTime: 0,
  });
  const [choice, setChoice] = useState<OAuthScope | null>(null);
  const [sending, setSending] = useState(false);
  const [decisionNotice, setDecisionNotice] = useState<Notice | null>(null);

  const retry = () => {
    setDecisionNotice(null);
    void read.refetch();
  };

  // The callback consumes the request one time, and it needs this browser
  // and this account, so the page follows it at most one time.
  const followed = useRef(false);
  const goToCallback = !read.isFetching && decided(read.data);
  useEffect(() => {
    if (goToCallback && !followed.current) {
      followed.current = true;
      window.location.assign(CALLBACK_PREFIX + encodeURIComponent(id));
    }
  }, [goToCallback, id]);

  if (framed) return <NoticeCard notice="framed" onRetry={retry} />;
  if (id === "") return <NoticeCard notice="expired" onRetry={retry} />;
  if (sending || goToCallback) return <Progress text={CONSENT_TEXT.sending} />;
  if (decisionNotice) return <NoticeCard notice={decisionNotice} onRetry={retry} />;
  if (read.isPending || read.isFetching) return <Progress text={CONSENT_TEXT.loading} />;
  if (read.isError) return <NoticeCard notice={noticeOfError(read.error)} onRetry={retry} />;

  const req = read.data;
  const stateNotice = noticeOfState(req);
  if (stateNotice) return <NoticeCard notice={stateNotice} onRetry={retry} />;

  const writeOffered = req.ceiling === "mcp:write";
  const scope: OAuthScope = writeOffered ? (choice ?? PRESELECTED_SCOPE) : "mcp:read";

  const decide = async (approve: boolean) => {
    setSending(true);
    try {
      const res = approve
        ? await approveOAuthRequest(req.id, req.nonce, scope)
        : await denyOAuthRequest(req.id, req.nonce);
      if (typeof res?.next === "string" && res.next.startsWith(CALLBACK_PREFIX)) {
        window.location.assign(res.next);
        return;
      }
      setDecisionNotice("failed");
    } catch (e) {
      if (e instanceof ApiError && e.status === 409 && e.code === "") {
        // The request expired, changed, or is decided. Read it again and show its state.
        void read.refetch();
      } else {
        setDecisionNotice(noticeOfError(e));
      }
    }
    setSending(false);
  };

  return (
    <Frame>
      {/* The bdi element isolates the client name, so a direction control
          character in the name cannot reorder the rest of the title. */}
      <h1 className={styles.title}>Allow <bdi>{req.client.name}</bdi> to use Varroa?</h1>
      <div className={styles.who}>
        <p className={styles.muted}>
          {CONSENT_TEXT.signedInAs} <strong>{req.signedInAs}</strong>.
        </p>
        <div>
          <ClientBadge client={req.client} />
        </div>
        <p>
          {CONSENT_TEXT.sendsBackTo} <code className={styles.host}>{req.redirectHost}</code>.
        </p>
        {req.client.loopbackOnly && (
          <div className={styles.warn} role="note">
            <WarnMark />
            <p>{CONSENT_TEXT.loopback}</p>
          </div>
        )}
      </div>
      <div className={styles.perm}>
        <fieldset className={styles.choices}>
          <legend className={styles.legend}>Access</legend>
          {(writeOffered ? (["mcp:write", "mcp:read"] as const) : (["mcp:read"] as const)).map((s) => (
            <label key={s} className={styles.option}>
              <input
                type="radio"
                name="oauth-scope"
                value={s}
                checked={scope === s}
                onChange={() => setChoice(s)}
              />
              <span>
                <b>{CHOICES[s].label}</b>
                <span className={styles.hint}>{CHOICES[s].hint}</span>
              </span>
            </label>
          ))}
          {!writeOffered && <p className={styles.note}>{CONSENT_TEXT.readOnlyAsked}</p>}
        </fieldset>
        <p className={styles.note}>
          <KeysPageText text={CONSENT_TEXT.roles} />
        </p>
        <div className={styles.actions}>
          <button type="button" className={styles.btn} onClick={() => void decide(false)}>
            Deny
          </button>
          <button type="button" className={`${styles.btn} ${styles.primaryAction}`} onClick={() => void decide(true)}>
            Allow
          </button>
        </div>
      </div>
    </Frame>
  );
}
