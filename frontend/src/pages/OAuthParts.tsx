import { Link } from "react-router-dom";

/** KEYS_PAGE is the phrase of an OAuth text that links to the API keys page. */
const KEYS_PAGE = "API keys page";

/**
 * KeysPageText renders a fixed OAuth text. The phrase "API keys page" links
 * to /api-keys, so the text content stays the exact text.
 */
export function KeysPageText({ text }: { text: string }) {
  const i = text.indexOf(KEYS_PAGE);
  if (i < 0) return <>{text}</>;
  return (
    <>
      {text.slice(0, i)}
      <Link to="/api-keys">{KEYS_PAGE}</Link>
      {text.slice(i + KEYS_PAGE.length)}
    </>
  );
}

/** BrandMark is the Varroa mark above the OAuth consent and error cards. */
export function BrandMark() {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" aria-hidden="true">
      <path d="M12 2.5 L20.5 7.25 L20.5 16.75 L12 21.5 L3.5 16.75 L3.5 7.25 Z" />
      <path d="M12 8 L15.5 10 L15.5 14 L12 16 L8.5 14 L8.5 10 Z" />
    </svg>
  );
}

/** AlertMark is the mark of a refusal or an error. */
export function AlertMark() {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <circle cx="12" cy="12" r="9.5" />
      <path d="M12 7.5v5.5M12 16.4v.1" />
    </svg>
  );
}

/** WarnMark is the mark of the loopback warning and of an unverified client. */
export function WarnMark() {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M12 3.5 22 20.5H2Z" />
      <path d="M12 10v4.5M12 17.6v.1" />
    </svg>
  );
}

/** CheckMark is the mark of a verified client. */
export function CheckMark() {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="m5 12.5 4.5 4.5L19 7.5" />
    </svg>
  );
}

/** InfoMark is the mark of a client that an administrator configured. */
export function InfoMark() {
  return (
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.9" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <circle cx="12" cy="12" r="9.5" />
      <path d="M12 11v5.5M12 7.6v.1" />
    </svg>
  );
}
