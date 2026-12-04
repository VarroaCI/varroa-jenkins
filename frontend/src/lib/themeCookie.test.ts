import { describe, it, expect } from "vitest";
import { themeCookieStrings } from "./themeCookie";

const ATTRS = "; Path=/; Max-Age=31536000; SameSite=Lax";

describe("themeCookieStrings", () => {
  it("writes host-only cookies when no domain is set", () => {
    expect(themeCookieStrings("dark", "rust", "", false)).toEqual([
      `varroa-theme=dark${ATTRS}`,
      `varroa-accent=rust${ATTRS}`,
    ]);
  });

  it("expires a host-only copy first when a domain is set", () => {
    expect(themeCookieStrings("light", "honey", ".example.com", false)).toEqual([
      "varroa-theme=; Path=/; Max-Age=0",
      `varroa-theme=light${ATTRS}; Domain=.example.com`,
      "varroa-accent=; Path=/; Max-Age=0",
      `varroa-accent=honey${ATTRS}; Domain=.example.com`,
    ]);
  });

  it("adds Secure on https", () => {
    const [, value] = themeCookieStrings("dark", "", "example.com", true);
    expect(value).toBe(`varroa-theme=dark${ATTRS}; Domain=example.com; Secure`);
  });

  it("drops a domain that does not match the pattern", () => {
    expect(themeCookieStrings("dark", "", "evil.com; Path=/x", false)).toEqual([
      `varroa-theme=dark${ATTRS}`,
    ]);
  });

  it("writes nothing for a value outside the allowlist", () => {
    expect(themeCookieStrings("dark\"><x", "teal", "", false)).toEqual([]);
  });
});
