import { useEffect } from "react";
import { useQuery } from "@tanstack/react-query";
import { useTheme } from "../context/ThemeContext";
import { authConfigQuery } from "../context/AuthContext";
import { writeThemeCookies } from "../lib/themeCookie";

/**
 * Writes the theme and accent cookies on the auth-config cookie domain, so the
 * wake page of a hibernated controller shows the dashboard choice. It writes
 * nothing until auth-config loads.
 */
export function useThemeCookieSync(): void {
  const { theme, accent } = useTheme();
  const { data, isSuccess } = useQuery(authConfigQuery);
  const cookieDomain = data?.cookieDomain ?? "";

  useEffect(() => {
    if (!isSuccess) return;
    writeThemeCookies(theme, accent, cookieDomain);
  }, [isSuccess, theme, accent, cookieDomain]);
}
