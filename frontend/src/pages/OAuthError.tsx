import { useSearchParams } from "react-router-dom";
import { AlertMark, BrandMark, KeysPageText } from "./OAuthParts";
import { FRAMED_TEXT, isFramed } from "./oauthFrame";
import styles from "./OAuthError.module.css";

/** OAuthErrorCode is a code of the MCP OAuth error page. */
export type OAuthErrorCode =
  | "invalid_client"
  | "invalid_redirect_uri"
  | "invalid_request"
  | "request_expired"
  | "request_used"
  | "wrong_browser"
  | "wrong_account"
  | "temporarily_unavailable"
  | "account_removed"
  | "grant_limit"
  | "server_error";

/**
 * OAUTH_ERROR_TEXT holds the fixed text of each code. The page shows no text
 * from the request.
 */
export const OAUTH_ERROR_TEXT: Record<OAuthErrorCode, string> = {
  invalid_client: "This app's registration is gone. Remove the Varroa server from the app and add it again.",
  invalid_redirect_uri: "The app asked to return to an address that it did not register. Varroa stopped the sign-in.",
  invalid_request: "The sign-in request from the app is not valid. Start the sign-in again in the app.",
  request_expired: "This sign-in request expired. Start the sign-in again in the app.",
  request_used: "This sign-in request is already complete. Return to the app.",
  wrong_browser: "This sign-in request started in another browser. Start the sign-in again in the app, in this browser.",
  wrong_account: "Another account approved this sign-in request. Start the sign-in again in the app.",
  temporarily_unavailable: "Varroa cannot complete the sign-in now. Try again in a minute.",
  account_removed: "Your account no longer exists. Ask an administrator.",
  grant_limit: "You have 50 connected apps. Revoke one on the API keys page, then try again.",
  server_error: "The sign-in failed. Start the sign-in again in the app.",
};

/** oauthErrorCode maps the code parameter to a known code. Each other value is server_error. */
export function oauthErrorCode(raw: string | null): OAuthErrorCode {
  return raw !== null && Object.prototype.hasOwnProperty.call(OAUTH_ERROR_TEXT, raw)
    ? (raw as OAuthErrorCode)
    : "server_error";
}

/**
 * OAuthError is the page of an MCP OAuth error that cannot go back to the
 * app. It is outside the login gate, and it reads only the code parameter.
 */
export default function OAuthError() {
  const [params] = useSearchParams();
  const code = oauthErrorCode(params.get("code"));
  const text = OAUTH_ERROR_TEXT[code];
  if (isFramed()) {
    return (
      <div className={styles.wrap}>
        <main className={styles.card}>
          <div className={styles.alert} role="alert">
            <AlertMark />
            <p>{FRAMED_TEXT}</p>
          </div>
        </main>
      </div>
    );
  }
  return (
    <div className={styles.wrap}>
      <div className={styles.brand}>
        <BrandMark />
        <span>Varroa</span>
      </div>
      <main className={styles.card}>
        <h1 className={styles.title}>Sign-in request</h1>
        <div className={styles.alert} role="alert">
          <AlertMark />
          <p>
            <KeysPageText text={text} />
          </p>
        </div>
        <p className={styles.code}>code: {code}</p>
      </main>
    </div>
  );
}
