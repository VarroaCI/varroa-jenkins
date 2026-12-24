import { createContext, useContext, useCallback, useEffect, useRef, useState } from "react";
import { queryOptions, useQuery, useQueryClient } from "@tanstack/react-query";
import { bffFetch } from "../hooks/useApi";
import { usePermissions } from "../hooks/usePermissions";
import type { MeResponse, Permissions, AuthConfig } from "../types/auth";

/** Auth phase for the explicit state machine. */
export type AuthPhase =
  | "loadingConfig"
  | "checkingSession"
  | "redirecting"
  | "callback"
  | "authenticated"
  | "loggedOut"
  | "error";

declare global {
  interface Window {
    /** The value that the chart renders in /telemetry-config.js. */
    __VARROA_TELEMETRY__?: { tracesEnabled?: boolean; samplerRatio?: number };
  }
}

interface AuthState {
  user: MeResponse | null;
  phase: AuthPhase;
  /** True when the /me query is loading (not yet resolved). */
  isLoading: boolean;
  isAuthenticated: boolean;
  permissions: Permissions | undefined;
  /** True while a signed-in user's permissions query has no answer yet. */
  permissionsLoading: boolean;
  /** The last error of the permissions query, or null. */
  permissionsError: Error | null;
  retryPermissions: () => void;
  authMode?: "oidc" | "local" | "ldap";
  /** True when declared local accounts sign in beside OIDC. */
  localAccounts: boolean;
  /** True when OAuth for the MCP endpoint is on. A missing field is false. */
  mcpOAuth: boolean;
  /** OIDC error description from provider callback. */
  authError?: string;
  login: (username?: string, password?: string) => Promise<void>;
  logout: () => Promise<void>;
}

const AuthContext = createContext<AuthState | null>(null);

/** The unauthenticated auth-config query, shared with the theme cookie sync. */
export const authConfigQuery = queryOptions({
  queryKey: ["auth-config"],
  queryFn: () => bffFetch<AuthConfig>("/auth-config"),
  staleTime: 300_000,
  refetchOnWindowFocus: false,
  retry: 1,
});

const PROGRESS_COPY: Record<string, string> = {
  loadingConfig: "Preparing sign-in",
  checkingSession: "Checking your session",
  redirecting: "Redirecting to sign in",
  callback: "Signing you in",
};

export { PROGRESS_COPY };

/** isLoginRoute reports whether pathname is the login route /login. */
function isLoginRoute(pathname: string): boolean {
  return pathname.replace(/\/+$/, "") === "/login";
}

/**
 * oidcReturnTarget is the return value of an OIDC login: the path and the
 * query of the page, when they start with one "/" that no "/" or "\" follows.
 * On the login route, the value is the return query parameter that the BFF
 * sets after an identity provider error, under the same rule. A value that
 * names the login route, and each other value, is "/". The BFF checks the
 * value again (returnTarget).
 */
export function oidcReturnTarget(loc: Pick<Location, "pathname" | "search">): string {
  let v = loc.pathname + loc.search;
  if (isLoginRoute(loc.pathname)) {
    v = new URLSearchParams(loc.search).get("return") ?? "";
    if (isLoginRoute(v.split("?", 1)[0])) return "/";
  }
  return /^\/(?![/\\])/.test(v) ? v : "/";
}

/** Follow a JSON redirect response by navigating to the returned location. */
async function followJSONRedirect(path: string): Promise<void> {
  try {
    const res: { redirect?: string } = await bffFetch(path, { method: "POST" });
    if (res?.redirect) {
      window.location.href = res.redirect;
    } else {
      window.location.href = "/login";
    }
  } catch {
    window.location.href = "/login";
  }
}

export function AuthProvider({ children }: { children: React.ReactNode }) {
  const queryClient = useQueryClient();
  const [phase, setPhase] = useState<AuthPhase>("loadingConfig");
  const [authError, setAuthError] = useState<string | undefined>();
  const prevModeRef = useRef<string | undefined>(undefined);

  useEffect(() => {
    const unauthorized = () => {
      try { localStorage.removeItem("varroa_id_token"); localStorage.removeItem("varroa_user"); } catch { /* noop */ }
      queryClient.setQueryData(["me"], null);
      setPhase("loggedOut");
    };
    window.addEventListener("varroa:unauthorized", unauthorized);
    return () => window.removeEventListener("varroa:unauthorized", unauthorized);
  }, [queryClient]);

  // Fetch auth config upfront (unauthenticated, cached).
  const { data: authConfig } = useQuery(authConfigQuery);

  const mode = authConfig?.mode;
  const localAccounts = authConfig?.localAccounts === true;
  const mcpOAuth = authConfig?.mcpOAuth === true;
  const prevMode = prevModeRef.current;
  prevModeRef.current = mode;

  // Phase transitions based on mode resolution.
  useEffect(() => {
    if (mode) {
      // Only transition from loadingConfig once the mode is known.
      if (phase === "loadingConfig") {
        setPhase("checkingSession");
      }
    } else if (prevMode !== undefined && mode === undefined) {
      // Mode changed from known to unknown — should not happen in practice.
      setPhase("loadingConfig");
    }
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mode]);

  // Check for OIDC callback error in URL.
  useEffect(() => {
    const params = new URLSearchParams(window.location.search);
    const err = params.get("error");
    if (err) {
      setAuthError(err);
      setPhase("error");
      // Remove only the error code without a reload. The other parameters
      // stay, because the next sign-in reads return and the page reads its
      // own request.
      params.delete("error");
      const rest = params.toString();
      window.history.replaceState({}, "", window.location.pathname + (rest ? `?${rest}` : ""));
    }
  }, []);

  const { data: user, isLoading } = useQuery({
    queryKey: ["me"],
    queryFn: () => bffFetch<MeResponse>("/me"),
    retry: 2,
    staleTime: 60_000,
    refetchOnWindowFocus: false,
    // Don't retry on 401 (logged out).
  });

  // Phase transitions based on /me result.
  useEffect(() => {
    if (!isLoading && mode) {
      if (user) {
        setPhase("authenticated");
        setAuthError(undefined);
      } else if (phase === "checkingSession") {
        setPhase("loggedOut");
      }
    }
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isLoading, user, mode]);

  const isAuthenticated = !isLoading && user != null;

  // The span route needs a session, so the tracing starts after the sign-in.
  // The library loads only when tracing is on. A failed load leaves it off.
  useEffect(() => {
    if (isAuthenticated && window.__VARROA_TELEMETRY__?.tracesEnabled) {
      import("../telemetry").then((m) => m.initTelemetry()).catch(() => undefined);
    }
  }, [isAuthenticated]);

  const {
    data: permissions,
    isPending: permissionsPending,
    error: permissionsError,
    refetch: refetchPermissions,
  } = usePermissions(isAuthenticated);
  const retryPermissions = useCallback(() => { void refetchPermissions(); }, [refetchPermissions]);
  // A disabled query also reports pending, so a signed-out user never loads.
  const permissionsLoading = isAuthenticated && permissionsPending;

  const login = useCallback(async (username?: string, password?: string) => {
    // Local/LDAP auth, or a local account beside OIDC: POST to /api/v1/login
    // with credentials.
    if ((mode === "local" || mode === "ldap" || localAccounts) && username && password) {
      // Set the phase only after the post succeeds. In oidc mode,
      // ProtectedRoute shows progress for checkingSession. That progress
      // replaces the form, and a refused post then shows no message.
      const res = await bffFetch<{ id_token: string; expires_in: number }>("/login", {
        method: "POST",
        body: JSON.stringify({ username, password }),
      });
      setPhase("checkingSession");
      localStorage.setItem("varroa_id_token", res.id_token);
      localStorage.setItem("varroa_user", username);
      await queryClient.invalidateQueries({ queryKey: ["me"] });
      queryClient.refetchQueries({ queryKey: ["me"] });
      // The page that asked for the login loads again with the new session.
      // The login route goes to the root. No location comes from the URL.
      if (isLoginRoute(window.location.pathname)) {
        window.location.assign("/");
      } else {
        window.location.reload();
      }
      return;
    }
    // OIDC: navigate to the BFF authorization endpoint.
    setPhase("redirecting");
    window.location.href = `/api/v1/auth/login?return=${encodeURIComponent(oidcReturnTarget(window.location))}`;
  }, [mode, localAccounts, queryClient]);

  const logout = useCallback(async () => {
    try {
      localStorage.removeItem("varroa_id_token");
    } catch { /* noop */ }
    try {
      localStorage.removeItem("varroa_user");
    } catch { /* noop */ }
    queryClient.setQueryData(["me"], null);
    setPhase("loggedOut");

    // Call the BFF logout endpoint and follow the JSON redirect.
    await followJSONRedirect("/logout");
  }, [queryClient]);

  return (
    <AuthContext.Provider value={{
      user: user ?? null,
      phase,
      isLoading,
      isAuthenticated,
      permissions,
      permissionsLoading,
      permissionsError,
      retryPermissions,
      authMode: mode,
      localAccounts,
      mcpOAuth,
      authError,
      login,
      logout,
    }}>
      {children}
    </AuthContext.Provider>
  );
}

/** useOptionalAuth reads the auth state, or null outside an AuthProvider. */
export function useOptionalAuth(): AuthState | null {
  return useContext(AuthContext);
}

export function useAuth(): AuthState {
  const ctx = useContext(AuthContext);
  if (!ctx) {
    throw new Error("useAuth must be used within an AuthProvider");
  }
  return ctx;
}
