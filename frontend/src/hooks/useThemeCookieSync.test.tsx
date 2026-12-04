import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, waitFor, act } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { ThemeProvider, useTheme } from "../context/ThemeContext";
import { bffFetch } from "../hooks/useApi";
import { useThemeCookieSync } from "./useThemeCookieSync";

vi.mock("../hooks/useApi", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../hooks/useApi")>();
  return { ...actual, bffFetch: vi.fn() };
});

const mockedFetch = vi.mocked(bffFetch);

function cookieValue(name: string): string | undefined {
  const pair = document.cookie.split("; ").find((c) => c.startsWith(`${name}=`));
  return pair?.slice(name.length + 1);
}

let themeSetter: ((t: "light" | "dark") => void) | null = null;

function SyncHost() {
  useThemeCookieSync();
  const { setTheme } = useTheme();
  themeSetter = setTheme;
  return null;
}

function wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return (
    <QueryClientProvider client={client}>
      <ThemeProvider>{children}</ThemeProvider>
    </QueryClientProvider>
  );
}

beforeEach(() => {
  mockedFetch.mockReset();
  localStorage.clear();
  themeSetter = null;
  document.cookie = "varroa-theme=; Path=/; Max-Age=0";
  document.cookie = "varroa-accent=; Path=/; Max-Age=0";
});

describe("useThemeCookieSync", () => {
  it("writes the theme cookies once auth-config loads, then follows setTheme", async () => {
    mockedFetch.mockResolvedValue({ mode: "oidc", localAccounts: false, cookieDomain: "" });
    render(<SyncHost />, { wrapper });

    await waitFor(() => expect(cookieValue("varroa-theme")).toBe("light"));
    expect(cookieValue("varroa-accent")).toBe("honey");

    act(() => themeSetter?.("dark"));
    await waitFor(() => expect(cookieValue("varroa-theme")).toBe("dark"));
  });

  it("writes no cookie when auth-config fails", async () => {
    mockedFetch.mockRejectedValue(new Error("down"));
    render(<SyncHost />, { wrapper });

    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(cookieValue("varroa-theme")).toBeUndefined();
    expect(cookieValue("varroa-accent")).toBeUndefined();
  });
});
