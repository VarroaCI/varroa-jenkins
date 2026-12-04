/** Cookie names read by the wake page of a hibernated controller. */
const THEME_COOKIE = "varroa-theme";
const ACCENT_COOKIE = "varroa-accent";
const THEMES = ["light", "dark"];
const ACCENTS = ["honey", "rust", "pollen", "propolis"];
const DOMAIN_PATTERN = /^\.?[a-z0-9-]+(\.[a-z0-9-]+)+$/i;

function cookieAttributes(domain: string | null, secure: boolean): string {
  let attrs = "; Path=/; Max-Age=31536000; SameSite=Lax";
  if (domain) attrs += `; Domain=${domain}`;
  if (secure) attrs += "; Secure";
  return attrs;
}

/**
 * Builds the document.cookie strings for the theme and the accent.
 * Only allowlisted values are written. With a valid cookie domain, each
 * cookie first expires any host-only copy of itself.
 */
export function themeCookieStrings(
  theme: string,
  accent: string,
  cookieDomain: string,
  secure: boolean,
): string[] {
  const domain = DOMAIN_PATTERN.test(cookieDomain) ? cookieDomain : null;
  const entries: [string, string][] = [];
  if (THEMES.includes(theme)) entries.push([THEME_COOKIE, theme]);
  if (ACCENTS.includes(accent)) entries.push([ACCENT_COOKIE, accent]);

  const out: string[] = [];
  for (const [name, value] of entries) {
    if (domain) out.push(`${name}=; Path=/; Max-Age=0`);
    out.push(`${name}=${value}${cookieAttributes(domain, secure)}`);
  }
  return out;
}

/** Writes the theme cookies for the wake page. */
export function writeThemeCookies(theme: string, accent: string, cookieDomain: string): void {
  const secure = location.protocol === "https:";
  for (const cookie of themeCookieStrings(theme, accent, cookieDomain, secure)) {
    document.cookie = cookie;
  }
}
