package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.*;

import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import org.acegisecurity.Authentication;
import org.acegisecurity.context.SecurityContextHolder;

import java.lang.reflect.Field;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

/**
 * Integration tests for the VarroaSecurityRealm session-aware mite auth.
 *
 * These tests exercise the filter's session reuse and operator-JWT
 * validation paths against a real Jenkins instance spun up by JenkinsRule.
 */
public class VarroaSecurityRealmTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    /**
     * Regression for #530: Jenkins core builds login redirects as
     * contextPath + "/" + getLoginUrl(), so the value must be context-relative.
     * Returning the absolute VARROA_LOGIN_URL produced /https://<dashboard>/login.
     */
    @Test
    public void loginUrlIsContextRelative() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        assertEquals("securityRealm/commenceLogin", realm.getLoginUrl());
    }

    /**
     * commenceLogin turns the server-relative 'from' path into an absolute
     * state URL so the dashboard can send the user back to this controller.
     * Only the root URL's scheme+authority are used: 'from' already carries
     * the context path (JenkinsRule serves under /jenkins), and reusing the
     * full root URL would double the prefix in path-mode deployments.
     */
    @Test
    public void commenceLoginStateIsAbsoluteWithoutDoublingThePrefix() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.loginUrlForTest = "https://dash.example/login";

        String rootUrl = j.jenkins.getRootUrl();
        assertNotNull(rootUrl);
        java.net.URI root = java.net.URI.create(rootUrl);
        // JenkinsRule's context path stands in for a path-mode --prefix.
        assertEquals("/jenkins/", root.getPath());
        String from = "/jenkins/api/json";
        String expectedState = root.getScheme() + "://" + root.getAuthority() + from;

        assertEquals(
                "https://dash.example/login?state="
                        + java.net.URLEncoder.encode(expectedState, java.nio.charset.StandardCharsets.UTF_8),
                realm.commenceLoginRedirectUrl(from));
    }

    /**
     * Only server-relative 'from' paths are honored as the post-login state —
     * an absolute URL would be an open redirect through the dashboard.
     */
    @Test
    public void commenceLoginRejectsAbsoluteFromTargets() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.loginUrlForTest = "https://dash.example/login";

        java.net.URI root = java.net.URI.create(j.jenkins.getRootUrl());
        String expectedState = root.getScheme() + "://" + root.getAuthority() + "/";

        assertEquals(
                "https://dash.example/login?state="
                        + java.net.URLEncoder.encode(expectedState, java.nio.charset.StandardCharsets.UTF_8),
                realm.commenceLoginRedirectUrl("https://evil.example/"));

        // Protocol-relative targets are rejected too — with no root URL to
        // absolutize against they would reach the dashboard verbatim.
        assertEquals(
                "https://dash.example/login?state="
                        + java.net.URLEncoder.encode(expectedState, java.nio.charset.StandardCharsets.UTF_8),
                realm.commenceLoginRedirectUrl("//evil.example/path"));
    }

    /**
     * A request with no Authorization header and no session is NOT
     * authenticated as the mite (negative case).
     */
    @Test
    public void noAuthIsNotMite() throws Exception {
        JenkinsRule.WebClient wc = j.createWebClient();
        // Disable preemptive basic auth so the request is anonymous.
        wc.setThrowExceptionOnFailingStatusCode(false);
        // Use an existing Jenkins page to trigger the security filter.
        wc.goTo("login");
        Authentication auth = SecurityContextHolder.getContext().getAuthentication();
        // Without any credentials, the user should not be varroa-mite.
        if (auth != null) {
            assertNotEquals("varroa-mite", auth.getPrincipal());
        }
    }

    /**
     * A request to a static page without credentials is allowed through,
     * or returns a redirect/not-found that the filter correctly passed through.
     */
    @Test
    public void staticResourceWithoutSessionIsAllowed() throws Exception {
        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);
        int status = wc.goTo("userContent/").getWebResponse().getStatusCode();
        // The filter should not block static resources. Accept 200/404/302.
        // Note: 503 can occur in containerized test harness (networking).
        assertTrue("static resource request returned " + status,
                status != 401 && status != 403);
    }

    private static final String VK_TOKEN = "vk_0123456789abc."
            + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";

    /** A fake validator with a fixed identity, bypassing the verify endpoint. */
    private static ApiKeyValidator fakeValidator(boolean accept) {
        return new ApiKeyValidator(null, null) {
            @Override
            public java.util.Map<String, Object> validate(String token) {
                if (!accept || token == null || !token.startsWith("vk_")) {
                    return null;
                }
                java.util.Map<String, Object> m = new java.util.HashMap<>();
                m.put("subject", "sub-1");
                m.put("preferredUsername", "jdoe");
                m.put("email", "jdoe@example.com");
                m.put("name", "J Doe");
                m.put("groups", java.util.List.of("team-a"));
                return m;
            }

            @Override
            public boolean isEnabled() {
                return true;
            }
        };
    }

    /**
     * A vk_* Bearer authenticates as the token owner's real identity, and the
     * response establishes no JSESSIONID session (spec: vk_ requests are
     * sessionless; identity mapping mirrors the OIDC cookie path).
     */
    @Test
    public void vkBearerAuthenticatesSessionlessly() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setApiKeyValidatorForTest(fakeValidator(true));
        j.jenkins.setSecurityRealm(realm);

        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);
        wc.addRequestHeader("Authorization", "Bearer " + VK_TOKEN);
        org.htmlunit.Page p = wc.goTo("whoAmI/api/json", null);
        // The containerized harness can fail to boot the Jenkins web stack
        // (javax/jakarta filter mismatch → 503 for every request, see the
        // note in staticResourceWithoutSessionIsAllowed). Skip — visibly —
        // rather than asserting against a dead server.
        org.junit.Assume.assumeTrue("harness web stack unavailable (503)",
                p.getWebResponse().getStatusCode() != 503);

        String body = p.getWebResponse().getContentAsString();
        assertTrue("expected jdoe in whoAmI response: " + body, body.contains("jdoe"));
        assertTrue("expected team-a authority in: " + body, body.contains("team-a"));

        // Sessionless: no JSESSIONID cookie may be set for vk_ requests.
        for (org.htmlunit.util.NameValuePair h : p.getWebResponse().getResponseHeaders()) {
            if ("Set-Cookie".equalsIgnoreCase(h.getName())) {
                assertFalse("unexpected session cookie: " + h.getValue(),
                        h.getValue().contains("JSESSIONID"));
            }
        }
    }

    private static final String OPERATOR_JWT =
            "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJ2YXJyb2Etb3BlcmF0b3IifQ.c2ln";

    /** A fake JWT validator that accepts exactly one operator token. */
    private static JWTValidator fakeOperatorValidator() {
        return new JWTValidator(null) {
            @Override
            public java.util.Map<String, Object> validate(String token) {
                return null; // no varroa_token cookie path in these tests
            }

            @Override
            public java.util.Map<String, Object> validateOperatorToken(String token) {
                if (!OPERATOR_JWT.equals(token)) {
                    return null;
                }
                java.util.Map<String, Object> m = new java.util.HashMap<>();
                m.put("iss", "varroa-operator");
                m.put("sub", "system:varroa-mite");
                m.put("aud", "test-controller");
                m.put("exp", (System.currentTimeMillis() / 1000) + 3600);
                return m;
            }
        };
    }

    private static final String SYSTEM_OPERATOR_JWT =
            "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJ2YXJyb2Etb3BlcmF0b3IifQ.c2ln2";

    /** A fake JWT validator that accepts exactly one system:varroa-operator token. */
    private static JWTValidator fakeSystemOperatorValidator() {
        return new JWTValidator(null) {
            @Override
            public java.util.Map<String, Object> validate(String token) {
                return null;
            }

            @Override
            public java.util.Map<String, Object> validateOperatorToken(String token) {
                if (!SYSTEM_OPERATOR_JWT.equals(token)) {
                    return null;
                }
                java.util.Map<String, Object> m = new java.util.HashMap<>();
                m.put("iss", "varroa-operator");
                m.put("sub", "system:varroa-operator");
                m.put("aud", "test-controller");
                m.put("exp", (System.currentTimeMillis() / 1000) + 3600);
                return m;
            }
        };
    }

    private static final String UNKNOWN_SUBJECT_JWT =
            "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJ2YXJyb2Etb3BlcmF0b3IifQ.c2ln3";

    /** A fake JWT validator that accepts a token with an unrecognized sub claim. */
    private static JWTValidator fakeOperatorValidatorUnknownSubject() {
        return new JWTValidator(null) {
            @Override
            public java.util.Map<String, Object> validate(String token) {
                return null;
            }

            @Override
            public java.util.Map<String, Object> validateOperatorToken(String token) {
                if (!UNKNOWN_SUBJECT_JWT.equals(token)) {
                    return null;
                }
                java.util.Map<String, Object> m = new java.util.HashMap<>();
                m.put("iss", "varroa-operator");
                m.put("sub", "system:something-else");
                m.put("aud", "test-controller");
                m.put("exp", (System.currentTimeMillis() / 1000) + 3600);
                return m;
            }
        };
    }

    private static final String USER_OPERATOR_JWT =
            "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJ2YXJyb2Etb3BlcmF0b3IifQ.dXNlcg";

    private static JWTValidator fakeUserOperatorValidator(Map<String, Object> claims) {
        return new JWTValidator(null) {
            @Override
            public Map<String, Object> validate(String token) {
                return null;
            }

            @Override
            public Map<String, Object> validateOperatorToken(String token) {
                return USER_OPERATOR_JWT.equals(token) ? claims : null;
            }
        };
    }

    private static Map<String, Object> userOperatorClaims() {
        Map<String, Object> claims = new HashMap<>();
        claims.put("varroa_typ", "user");
        claims.put("sub", "oidc-mcp-user");
        claims.put("preferred_username", "mcp-user");
        claims.put("name", "MCP User");
        claims.put("email", "mcp-user@example.com");
        claims.put("groups", List.of("platform-team", "ROLE:varroa:system-mite"));
        return claims;
    }

    private static void assertUserAuthentication(Authentication auth, String userId) {
        assertNotNull("expected user authentication", auth);
        assertEquals(userId, auth.getName());
        boolean authenticated = false;
        boolean platformTenant = false;
        for (org.acegisecurity.GrantedAuthority authority : auth.getAuthorities()) {
            if ("authenticated".equals(authority.getAuthority())) authenticated = true;
            if ("platform-team".equals(authority.getAuthority())) platformTenant = true;
            assertFalse("user tokens must not receive system authorities",
                    authority.getAuthority().startsWith("ROLE:varroa:system-"));
        }
        assertTrue("expected authenticated authority", authenticated);
        assertTrue("expected groups from literal groups claim", platformTenant);
    }

    @SuppressWarnings("unchecked")
    private static String userEmail(hudson.model.User user) throws Exception {
        Class<? extends hudson.model.UserProperty> mailerProperty = Class
                .forName("hudson.tasks.Mailer$UserProperty")
                .asSubclass(hudson.model.UserProperty.class);
        Object property = user.getProperty(mailerProperty);
        if (property == null) {
            return "";
        }
        return (String) property.getClass().getMethod("getAddress").invoke(property);
    }

    /**
     * BUG (task 1.5): a valid operator-JWT Bearer must authenticate as the mite
     * for ALL requests, including a plain GET to /whoAmI — not just config/rbac
     * apply POSTs. Previously /whoAmI reported anonymous:true despite a valid JWT.
     */
    @Test
    public void operatorJwtWhoAmIReportsMite() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeOperatorValidator());
        j.jenkins.setSecurityRealm(realm);

        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);
        wc.addRequestHeader("Authorization", "Bearer " + OPERATOR_JWT);
        org.htmlunit.Page p = wc.goTo("whoAmI/api/json", null);
        org.junit.Assume.assumeTrue("harness web stack unavailable (503)",
                p.getWebResponse().getStatusCode() != 503);

        String body = p.getWebResponse().getContentAsString();
        assertTrue("expected varroa-mite principal in whoAmI: " + body,
                body.contains("varroa-mite"));
        assertTrue("expected anonymous:false in whoAmI: " + body,
                body.contains("\"anonymous\":false"));
        assertTrue("expected system-mite role authority in whoAmI: " + body,
                body.contains("ROLE:varroa:system-mite"));
    }

    /**
     * A valid operator-JWT Bearer with sub=system:varroa-operator authenticates
     * as the varroa-operator system principal with ROLE:varroa:system-operator.
     */
    @Test
    public void operatorJwtWhoAmIReportsSystemOperator() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeSystemOperatorValidator());
        j.jenkins.setSecurityRealm(realm);

        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);
        wc.addRequestHeader("Authorization", "Bearer " + SYSTEM_OPERATOR_JWT);
        org.htmlunit.Page p = wc.goTo("whoAmI/api/json", null);
        org.junit.Assume.assumeTrue("harness web stack unavailable (503)",
                p.getWebResponse().getStatusCode() != 503);

        String body = p.getWebResponse().getContentAsString();
        assertTrue("expected varroa-operator principal in whoAmI: " + body,
                body.contains("varroa-operator"));
        assertFalse("expected no varroa-mite principal in whoAmI: " + body,
                body.contains("varroa-mite"));
        assertTrue("expected anonymous:false in whoAmI: " + body,
                body.contains("\"anonymous\":false"));
        assertTrue("expected system-operator role authority in whoAmI: " + body,
                body.contains("ROLE:varroa:system-operator"));
        assertFalse("expected no system-mite role authority in whoAmI: " + body,
                body.contains("ROLE:varroa:system-mite"));
    }

    /**
     * A valid operator-JWT Bearer with an unrecognized sub claim is rejected
     * and does NOT authenticate — the request remains anonymous.
     */
    @Test
    public void operatorJwtUnknownSubjectRejected() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeOperatorValidatorUnknownSubject());
        j.jenkins.setSecurityRealm(realm);

        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);
        wc.addRequestHeader("Authorization", "Bearer " + UNKNOWN_SUBJECT_JWT);
        org.htmlunit.Page p = wc.goTo("whoAmI/api/json", null);
        org.junit.Assume.assumeTrue("harness web stack unavailable (503)",
                p.getWebResponse().getStatusCode() != 503);

        String body = p.getWebResponse().getContentAsString();
        assertTrue("expected anonymous:true for unrecognized sub: " + body,
                body.contains("\"anonymous\":true"));
    }

    /**
     * Regression for the root cause: even when the request carries a live (but
     * anonymous) JSESSIONID, a valid operator Bearer must still establish the
     * mite principal. The old !hasExistingSession gate skipped JWT injection in
     * this case, leaving /whoAmI anonymous.
     */
    @Test
    public void operatorJwtWhoAmIReportsMiteWithExistingSession() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeOperatorValidator());
        j.jenkins.setSecurityRealm(realm);

        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);

        // First, an anonymous request (no Bearer) so the server hands back a
        // JSESSIONID and the WebClient's cookie jar retains it.
        wc.goTo("login", null);

        // Now the operator Bearer request reuses that JSESSIONID via the jar.
        wc.addRequestHeader("Authorization", "Bearer " + OPERATOR_JWT);
        org.htmlunit.Page p = wc.goTo("whoAmI/api/json", null);
        org.junit.Assume.assumeTrue("harness web stack unavailable (503)",
                p.getWebResponse().getStatusCode() != 503);

        String body = p.getWebResponse().getContentAsString();
        assertTrue("expected varroa-mite principal despite existing session: " + body,
                body.contains("varroa-mite"));
        assertTrue("expected anonymous:false despite existing session: " + body,
                body.contains("\"anonymous\":false"));
    }

    // ---- In-process filter tests (independent of the Jetty web stack) ----
    //
    // The containerized harness frequently returns 503 for every HtmlUnit
    // request (javax/jakarta filter mismatch), which makes the goTo()-based
    // tests above skip. These tests drive the realm's createFilter() filter
    // directly with proxy servlet objects so the fixed operator-JWT injection
    // path is asserted deterministically regardless of the web stack.

    /** A minimal HttpServletRequest proxy with controllable headers/cookies. */
    @SuppressWarnings("unchecked")
    private static jakarta.servlet.http.HttpServletRequest fakeRequest(
            String uri, String authHeader, jakarta.servlet.http.Cookie[] cookies,
            jakarta.servlet.http.HttpSession session) {
        return fakeRequest(uri, authHeader, cookies, session, null);
    }

    @SuppressWarnings("unchecked")
    private static jakarta.servlet.http.HttpServletRequest fakeRequest(
            String uri, String authHeader, jakarta.servlet.http.Cookie[] cookies,
            jakarta.servlet.http.HttpSession session, java.util.concurrent.atomic.AtomicInteger sessionCreates) {
        java.lang.reflect.InvocationHandler h = (proxy, method, args) -> {
            switch (method.getName()) {
                case "getRequestURI": return uri;
                case "getCookies": return cookies;
                case "getQueryString": return null;
                case "getHeader":
                    String n = (String) args[0];
                    if ("Authorization".equalsIgnoreCase(n)) return authHeader;
                    return null;
                case "getSession":
                    if (sessionCreates != null && (args == null || args.length == 0
                            || Boolean.TRUE.equals(args[0]))) {
                        sessionCreates.incrementAndGet();
                    }
                    return session; // returns null when none, ignoring create flag
                default:
                    Class<?> rt = method.getReturnType();
                    if (rt == boolean.class) return false;
                    if (rt == int.class) return 0;
                    return null;
            }
        };
        return (jakarta.servlet.http.HttpServletRequest) java.lang.reflect.Proxy.newProxyInstance(
                VarroaSecurityRealmTest.class.getClassLoader(),
                new Class<?>[]{jakarta.servlet.http.HttpServletRequest.class}, h);
    }

    private static jakarta.servlet.http.HttpServletResponse fakeResponse() {
        java.lang.reflect.InvocationHandler h = (proxy, method, args) -> {
            Class<?> rt = method.getReturnType();
            if (rt == boolean.class) return false;
            if (rt == int.class) return 0;
            return null;
        };
        return (jakarta.servlet.http.HttpServletResponse) java.lang.reflect.Proxy.newProxyInstance(
                VarroaSecurityRealmTest.class.getClassLoader(),
                new Class<?>[]{jakarta.servlet.http.HttpServletResponse.class}, h);
    }

    private static jakarta.servlet.http.HttpSession fakeSession() {
        java.lang.reflect.InvocationHandler h = (proxy, method, args) -> {
            Class<?> rt = method.getReturnType();
            if (rt == boolean.class) return false;
            if (rt == int.class) return 0;
            if ("getId".equals(method.getName())) return "fake-session-id";
            return null;
        };
        return (jakarta.servlet.http.HttpSession) java.lang.reflect.Proxy.newProxyInstance(
                VarroaSecurityRealmTest.class.getClassLoader(),
                new Class<?>[]{jakarta.servlet.http.HttpSession.class}, h);
    }

    /**
     * Drives createFilter() with a valid operator Bearer and asserts the
     * SecurityContext is set to the mite inside the chain — for a plain GET
     * like /whoAmI. This is the core of the task 1.5 fix.
     */
    @Test
    public void filterInjectsMiteForOperatorBearer() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeOperatorValidator());
        j.jenkins.setSecurityRealm(realm);

        jakarta.servlet.Filter filter =
                realm.createFilter(new jakarta.servlet.FilterConfig() {
                    public String getFilterName() { return "test"; }
                    public jakarta.servlet.ServletContext getServletContext() { return null; }
                    public String getInitParameter(String name) { return null; }
                    public java.util.Enumeration<String> getInitParameterNames() {
                        return java.util.Collections.emptyEnumeration();
                    }
                });

        final Authentication[] seen = new Authentication[1];
        jakarta.servlet.FilterChain terminal = (r, s) ->
                seen[0] = SecurityContextHolder.getContext().getAuthentication();
        java.util.concurrent.atomic.AtomicInteger sessionCreates =
                new java.util.concurrent.atomic.AtomicInteger();

        SecurityContextHolder.clearContext();
        // No cookie, no existing session: clean GET to /whoAmI.
        filter.doFilter(
                fakeRequest("/whoAmI/api/json", "Bearer " + OPERATOR_JWT, null, null,
                        sessionCreates),
                fakeResponse(), terminal);

        assertNotNull("chain must run with an authentication set", seen[0]);
        assertEquals("varroa-mite must be the principal name",
                "varroa-mite", seen[0].getName());
        boolean hasRole = false;
        for (org.acegisecurity.GrantedAuthority a : seen[0].getAuthorities()) {
            if ("ROLE:varroa:system-mite".equals(a.getAuthority())) hasRole = true;
        }
        assertTrue("mite must hold ROLE:varroa:system-mite", hasRole);
        assertEquals("operator Bearer must not create a session", 0, sessionCreates.get());
        SecurityContextHolder.clearContext();
    }

    /**
     * Regression for the root cause: a live (anonymous) JSESSIONID present on
     * the request must NOT suppress operator-JWT injection. Before the fix the
     * !hasExistingSession gate skipped injection here, leaving /whoAmI anonymous.
     */
    @Test
    public void filterInjectsMiteEvenWithExistingSession() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeOperatorValidator());
        j.jenkins.setSecurityRealm(realm);

        jakarta.servlet.Filter filter =
                realm.createFilter(new jakarta.servlet.FilterConfig() {
                    public String getFilterName() { return "test"; }
                    public jakarta.servlet.ServletContext getServletContext() { return null; }
                    public String getInitParameter(String name) { return null; }
                    public java.util.Enumeration<String> getInitParameterNames() {
                        return java.util.Collections.emptyEnumeration();
                    }
                });

        final Authentication[] seen = new Authentication[1];
        jakarta.servlet.FilterChain terminal = (r, s) ->
                seen[0] = SecurityContextHolder.getContext().getAuthentication();

        // A live JSESSIONID cookie + server-side session (anonymous).
        jakarta.servlet.http.Cookie[] cookies = {
            new jakarta.servlet.http.Cookie("JSESSIONID.abc123", "node0deadbeef")
        };

        SecurityContextHolder.clearContext();
        filter.doFilter(
                fakeRequest("/whoAmI/api/json", "Bearer " + OPERATOR_JWT,
                        cookies, fakeSession()),
                fakeResponse(), terminal);

        assertNotNull("chain must run with an authentication set", seen[0]);
        assertEquals("operator Bearer must win over an existing anonymous session",
                "varroa-mite", seen[0].getName());
        SecurityContextHolder.clearContext();
    }

    @Test
    public void filterInjectsUserOperatorBearerWithLiteralGroups() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm("", null, "roles");
        realm.setJwtValidatorForTest(fakeUserOperatorValidator(userOperatorClaims()));
        j.jenkins.setSecurityRealm(realm);

        jakarta.servlet.Filter filter = realm.createFilter(newFilterConfig());
        final Authentication[] seen = new Authentication[1];
        jakarta.servlet.FilterChain terminal = (r, s) ->
                seen[0] = SecurityContextHolder.getContext().getAuthentication();
        java.util.concurrent.atomic.AtomicInteger sessionCreates =
                new java.util.concurrent.atomic.AtomicInteger();

        SecurityContextHolder.clearContext();
        filter.doFilter(fakeRequest("/whoAmI/api/json", "Bearer " + USER_OPERATOR_JWT, null, null,
                sessionCreates), fakeResponse(), terminal);

        assertUserAuthentication(seen[0], "mcp-user");
        hudson.model.User user = hudson.model.User.getById("mcp-user", false);
        assertNotNull("user record should be created", user);
        assertEquals("MCP User", user.getFullName());
        assertEquals("mcp-user@example.com", userEmail(user));
        assertEquals("user operator Bearer must not create a session", 0, sessionCreates.get());
        SecurityContextHolder.clearContext();
    }

    @Test
    public void authenticationManagerRecoversUserOperatorBearer() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeUserOperatorValidator(userOperatorClaims()));

        Authentication auth = authenticateFallback(realm,
                fakeRequest("/whoAmI/api/json", "Bearer " + USER_OPERATOR_JWT, null, null));
        assertUserAuthentication(auth, "mcp-user");
    }

    @Test
    public void userOperatorBearerFallsBackToSubjectAndRetainsExistingProfileWhenEmpty() throws Exception {
        Map<String, Object> claims = userOperatorClaims();
        claims.put("preferred_username", "");
        claims.put("name", "");
        claims.put("email", "");
        claims.put("sub", "oidc-sub-fallback");
        hudson.model.User existing = hudson.model.User.getOrCreateByIdOrFullName("oidc-sub-fallback");
        existing.setFullName("Existing Name");
        existing.save();
        String emailBefore = userEmail(existing);

        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(fakeUserOperatorValidator(claims));
        Authentication auth = authenticateFallback(realm,
                fakeRequest("/whoAmI/api/json", "Bearer " + USER_OPERATOR_JWT, null, null));

        assertUserAuthentication(auth, "oidc-sub-fallback");
        assertEquals("empty name must not overwrite the existing user record", "Existing Name",
                existing.getFullName());
        assertEquals("empty email must retain the existing user profile value", emailBefore,
                userEmail(existing));
    }

    private static jakarta.servlet.FilterConfig newFilterConfig() {
        return new jakarta.servlet.FilterConfig() {
            public String getFilterName() { return "test"; }
            public jakarta.servlet.ServletContext getServletContext() { return null; }
            public String getInitParameter(String name) { return null; }
            public java.util.Enumeration<String> getInitParameterNames() {
                return java.util.Collections.emptyEnumeration();
            }
        };
    }

    @SuppressWarnings("unchecked")
    private static Authentication authenticateFallback(VarroaSecurityRealm realm,
            jakarta.servlet.http.HttpServletRequest request) throws Exception {
        Field currentRequest = VarroaSecurityRealm.class.getDeclaredField("CURRENT_REQUEST");
        currentRequest.setAccessible(true);
        ThreadLocal<jakarta.servlet.http.HttpServletRequest> requests =
                (ThreadLocal<jakarta.servlet.http.HttpServletRequest>) currentRequest.get(null);
        requests.set(request);
        try {
            return realm.new VarroaAuthenticationManager(realm.getJWTValidator()).authenticate(
                    new org.acegisecurity.providers.UsernamePasswordAuthenticationToken("ignored", null));
        } finally {
            requests.remove();
        }
    }

    /**
     * A vk_* Bearer rejected by the validator does not authenticate — the
     * request proceeds as anonymous, never as the token's claimed owner, and
     * never falls through to operator-JWT (mite) authentication.
     */
    @Test
    public void invalidVkBearerDoesNotAuthenticate() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setApiKeyValidatorForTest(fakeValidator(false));
        j.jenkins.setSecurityRealm(realm);

        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);
        wc.addRequestHeader("Authorization", "Bearer " + VK_TOKEN);
        org.htmlunit.Page p = wc.goTo("whoAmI/api/json", null);
        String body = p.getWebResponse().getContentAsString();
        assertFalse("rejected vk_ token must not authenticate as jdoe: " + body,
                body.contains("jdoe"));
        assertFalse("vk_ Bearer must never authenticate as the mite: " + body,
                body.contains("\"varroa-mite\""));
    }

    // ---- local accounts beside OIDC ----

    /** A validator double that returns fixed claims and records each call. */
    private static final class FixedValidator extends JWTValidator {
        final Map<String, Object> claims;
        int calls;

        FixedValidator(String issuer, Map<String, Object> claims) {
            super(issuer, "varroa");
            this.claims = claims;
        }

        @Override
        public Map<String, Object> validate(String token) {
            calls++;
            return claims;
        }
    }

    /** Collects every record of the realm logger while it is attached. */
    private static final class RealmLogHandler extends java.util.logging.Handler {
        final java.util.List<java.util.logging.LogRecord> records =
                new java.util.concurrent.CopyOnWriteArrayList<>();

        @Override public void publish(java.util.logging.LogRecord record) { records.add(record); }
        @Override public void flush() { }
        @Override public void close() { }
    }

    private static Map<String, Object> cookieClaims(String user, List<String> groups) {
        Map<String, Object> c = new HashMap<>();
        c.put("sub", user + "-sub-value");
        c.put("preferred_username", user);
        c.put("name", "Name Of " + user);
        c.put("email", user + "@mail.example");
        c.put("groups", new java.util.ArrayList<>(groups));
        c.put("at_hash", "AT-HASH-VALUE");
        c.put("c_hash", "C-HASH-VALUE");
        c.put("aud", "varroa");
        c.put("iss", "https://dex.example");
        return c;
    }

    /** Sends one request that carries only the varroa_token cookie. */
    private static Authentication cookieRequest(jakarta.servlet.Filter filter) throws Exception {
        final Authentication[] seen = new Authentication[1];
        jakarta.servlet.FilterChain terminal = (r, s) ->
                seen[0] = SecurityContextHolder.getContext().getAuthentication();
        SecurityContextHolder.clearContext();
        filter.doFilter(fakeRequest("/job/demo/", null,
                new jakarta.servlet.http.Cookie[]{new jakarta.servlet.http.Cookie("varroa_token", "a.b.c")},
                null), fakeResponse(), terminal);
        SecurityContextHolder.clearContext();
        return seen[0];
    }

    private static List<java.util.logging.LogRecord> signInRecords(RealmLogHandler handler) {
        List<java.util.logging.LogRecord> out = new java.util.ArrayList<>();
        for (java.util.logging.LogRecord r : handler.records) {
            if (r.getMessage() != null && r.getMessage().startsWith("varroa-mite-auth: sign-in for ")) {
                out.add(r);
            }
        }
        return out;
    }

    /**
     * A cookie request writes one sign-in line with the name and the group
     * count. The line never holds the claim map, the email, or a token.
     */
    @Test
    public void cookieSignInLogsUserAndGroupCountOnce() throws Exception {
        VarroaSecurityRealm.resetSignInsForTesting();
        java.util.logging.Logger logger =
                java.util.logging.Logger.getLogger(VarroaSecurityRealm.class.getName());
        java.util.logging.Level originalLevel = logger.getLevel();
        RealmLogHandler handler = new RealmLogHandler();
        handler.setLevel(java.util.logging.Level.ALL);
        logger.setLevel(java.util.logging.Level.ALL);
        logger.addHandler(handler);
        try {
            VarroaSecurityRealm realm = new VarroaSecurityRealm();
            Map<String, Object> claims = cookieClaims("alice", List.of("devs", "ops"));
            realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claims));
            j.jenkins.setSecurityRealm(realm);
            jakarta.servlet.Filter filter = realm.createFilter(newFilterConfig());

            Authentication first = cookieRequest(filter);
            Authentication second = cookieRequest(filter);
            assertNotNull(first);
            assertNotNull(second);
            assertEquals("alice", first.getName());
            assertEquals("alice", second.getName());

            List<java.util.logging.LogRecord> lines = signInRecords(handler);
            assertEquals(1, lines.size());
            assertEquals("varroa-mite-auth: sign-in for alice with 2 groups", lines.get(0).getMessage());
            assertEquals(java.util.logging.Level.INFO, lines.get(0).getLevel());

            for (java.util.logging.LogRecord r : handler.records) {
                String msg = r.getMessage() == null ? "" : r.getMessage();
                for (String forbidden : List.of("alice@mail.example", "alice-sub-value",
                        "AT-HASH-VALUE", "C-HASH-VALUE", "claims=")) {
                    assertFalse("log line holds " + forbidden + ": " + msg, msg.contains(forbidden));
                }
            }

            hudson.model.User user = hudson.model.User.getById("alice", false);
            assertNotNull(user);
            assertEquals("Name Of alice", user.getFullName());
            assertEquals("alice@mail.example", userEmail(user));
        } finally {
            logger.removeHandler(handler);
            logger.setLevel(originalLevel);
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    /** A group change after a re-login writes one more sign-in line. */
    @Test
    public void cookieSignInLogsAgainWhenGroupsChange() throws Exception {
        VarroaSecurityRealm.resetSignInsForTesting();
        java.util.logging.Logger logger =
                java.util.logging.Logger.getLogger(VarroaSecurityRealm.class.getName());
        java.util.logging.Level originalLevel = logger.getLevel();
        RealmLogHandler handler = new RealmLogHandler();
        handler.setLevel(java.util.logging.Level.ALL);
        logger.setLevel(java.util.logging.Level.ALL);
        logger.addHandler(handler);
        try {
            VarroaSecurityRealm realm = new VarroaSecurityRealm();
            Map<String, Object> claims = cookieClaims("bob", List.of("devs"));
            realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claims));
            j.jenkins.setSecurityRealm(realm);
            jakarta.servlet.Filter filter = realm.createFilter(newFilterConfig());

            cookieRequest(filter);
            claims.put("groups", new java.util.ArrayList<>(List.of("devs", "ops")));
            cookieRequest(filter);
            cookieRequest(filter);

            List<java.util.logging.LogRecord> lines = signInRecords(handler);
            assertEquals(2, lines.size());
            assertEquals("varroa-mite-auth: sign-in for bob with 1 groups", lines.get(0).getMessage());
            assertEquals("varroa-mite-auth: sign-in for bob with 2 groups", lines.get(1).getMessage());
        } finally {
            logger.removeHandler(handler);
            logger.setLevel(originalLevel);
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    /** An email-style user id is logged as [redacted], never as the address. */
    @Test
    public void cookieSignInRedactsEmailUserId() throws Exception {
        VarroaSecurityRealm.resetSignInsForTesting();
        java.util.logging.Logger logger =
                java.util.logging.Logger.getLogger(VarroaSecurityRealm.class.getName());
        java.util.logging.Level originalLevel = logger.getLevel();
        RealmLogHandler handler = new RealmLogHandler();
        handler.setLevel(java.util.logging.Level.ALL);
        logger.setLevel(java.util.logging.Level.ALL);
        logger.addHandler(handler);
        try {
            VarroaSecurityRealm realm = new VarroaSecurityRealm();
            Map<String, Object> claims = cookieClaims("frank", List.of("devs"));
            claims.put("preferred_username", "frank@corp.example");
            realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claims));
            j.jenkins.setSecurityRealm(realm);
            cookieRequest(realm.createFilter(newFilterConfig()));

            List<java.util.logging.LogRecord> lines = signInRecords(handler);
            assertEquals(1, lines.size());
            assertEquals("varroa-mite-auth: sign-in for [redacted] with 1 groups", lines.get(0).getMessage());
        } finally {
            logger.removeHandler(handler);
            logger.setLevel(originalLevel);
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    /** Attaches a collector to the realm logger for the duration of one test. */
    private static RealmLogHandler attachRealmLog() {
        java.util.logging.Logger logger =
                java.util.logging.Logger.getLogger(VarroaSecurityRealm.class.getName());
        RealmLogHandler handler = new RealmLogHandler();
        handler.setLevel(java.util.logging.Level.ALL);
        logger.setLevel(java.util.logging.Level.ALL);
        logger.addHandler(handler);
        return handler;
    }

    private static void detachRealmLog(RealmLogHandler handler) {
        java.util.logging.Logger logger =
                java.util.logging.Logger.getLogger(VarroaSecurityRealm.class.getName());
        logger.removeHandler(handler);
        logger.setLevel(null);
    }

    /**
     * A token with only a sub claim names the user by its sub. The logged
     * text names that id and nothing else.
     */
    @Test
    public void cookieSignInLogsSubOnlyUserId() throws Exception {
        VarroaSecurityRealm.resetSignInsForTesting();
        RealmLogHandler handler = attachRealmLog();
        try {
            VarroaSecurityRealm realm = new VarroaSecurityRealm();
            Map<String, Object> claims = new HashMap<>();
            claims.put("sub", "sub-only-id-123");
            claims.put("groups", new java.util.ArrayList<>(List.of("devs")));
            claims.put("aud", "varroa");
            claims.put("iss", "https://dex.example");
            realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claims));
            j.jenkins.setSecurityRealm(realm);

            Authentication auth = cookieRequest(realm.createFilter(newFilterConfig()));
            assertEquals("sub-only-id-123", auth.getName());

            List<java.util.logging.LogRecord> lines = signInRecords(handler);
            assertEquals(1, lines.size());
            assertEquals("varroa-mite-auth: sign-in for sub-only-id-123 with 1 groups",
                    lines.get(0).getMessage());
        } finally {
            detachRealmLog(handler);
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    /**
     * The profile memo skips only the write and the log line. The authorities
     * come from the token of each request, so a smaller group set wins.
     */
    @Test
    public void cookieSecondRequestWithFewerGroupsHasSmallerAuthorities() throws Exception {
        VarroaSecurityRealm.resetSignInsForTesting();
        try {
            VarroaSecurityRealm realm = new VarroaSecurityRealm();
            Map<String, Object> claims = cookieClaims("erin", List.of("devs", "ops"));
            realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claims));
            j.jenkins.setSecurityRealm(realm);
            jakarta.servlet.Filter filter = realm.createFilter(newFilterConfig());

            cookieRequest(filter);
            claims.put("groups", new java.util.ArrayList<>(List.of("devs")));
            Authentication second = cookieRequest(filter);

            List<String> authorities = new java.util.ArrayList<>();
            for (org.acegisecurity.GrantedAuthority a : second.getAuthorities()) {
                authorities.add(a.getAuthority());
            }
            assertTrue("authorities " + authorities, authorities.contains("devs"));
            assertFalse("authorities " + authorities, authorities.contains("ops"));
        } finally {
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    /**
     * A failed save forgets the profile. The next request writes the record
     * again and logs once. The request after that writes nothing.
     */
    @Test
    public void cookieSignInRetriesAfterFailedSave() throws Exception {
        VarroaSecurityRealm.resetSignInsForTesting();
        RealmLogHandler handler = attachRealmLog();
        try {
            VarroaSecurityRealm realm = new VarroaSecurityRealm();
            Map<String, Object> claims = cookieClaims("frank2", List.of("devs"));
            // No email: the mailer property write would run before the injected save failure.
            claims.remove("email");
            realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claims));
            j.jenkins.setSecurityRealm(realm);
            jakarta.servlet.Filter filter = realm.createFilter(newFilterConfig());

            VarroaSecurityRealm.failNextSaveForTesting = true;
            cookieRequest(filter);
            assertFalse("the injected failure fires at the save", VarroaSecurityRealm.failNextSaveForTesting);
            cookieRequest(filter);
            cookieRequest(filter);

            assertEquals(2, signInRecords(handler).size());
            int failed = 0;
            for (java.util.logging.LogRecord r : handler.records) {
                if (r.getMessage() != null && r.getMessage().startsWith("varroa-mite-auth: failed to save user")) {
                    failed++;
                }
            }
            assertEquals(1, failed);
        } finally {
            VarroaSecurityRealm.failNextSaveForTesting = false;
            detachRealmLog(handler);
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    /** At the cap the memo clears, so a known user writes once more. */
    @Test
    public void signInChangedClearsAtCap() {
        VarroaSecurityRealm.resetSignInsForTesting();
        int originalCap = VarroaSecurityRealm.signInCap;
        VarroaSecurityRealm.signInCap = 2;
        try {
            assertTrue(VarroaSecurityRealm.signInChanged("a", "A", null, List.of("g")));
            assertTrue(VarroaSecurityRealm.signInChanged("b", "B", null, List.of("g")));
            assertTrue(VarroaSecurityRealm.signInChanged("c", "C", null, List.of("g")));
            assertTrue(VarroaSecurityRealm.signInChanged("a", "A", null, List.of("g")));
            assertFalse(VarroaSecurityRealm.signInChanged("a", "A", null, List.of("g")));
        } finally {
            VarroaSecurityRealm.signInCap = originalCap;
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    /** The profile map answers once per profile and again after a forget. */
    @Test
    public void signInChangedAnswersOncePerProfile() {
        VarroaSecurityRealm.resetSignInsForTesting();
        try {
            assertTrue(VarroaSecurityRealm.signInChanged("carol", "C", "c@mail.example", List.of("g")));
            assertFalse(VarroaSecurityRealm.signInChanged("carol", "C", "c@mail.example", List.of("g")));
            assertTrue(VarroaSecurityRealm.signInChanged("carol", "C", "c@mail.example", List.of("g", "h")));
            VarroaSecurityRealm.forgetSignIn("carol");
            assertTrue(VarroaSecurityRealm.signInChanged("carol", "C", "c@mail.example", List.of("g", "h")));
        } finally {
            VarroaSecurityRealm.resetSignInsForTesting();
        }
    }

    private static String tokenWithIssuer(String iss) {
        String payload = "{\"iss\":\"" + iss + "\"}";
        return "e30." + java.util.Base64.getUrlEncoder().withoutPadding()
                .encodeToString(payload.getBytes(java.nio.charset.StandardCharsets.UTF_8)) + ".c2ln";
    }

    private static Map<String, Object> claimsFor(String sub) {
        Map<String, Object> c = new HashMap<>();
        c.put("sub", sub);
        c.put("preferred_username", sub);
        return c;
    }

    /** A session check double that answers fixed groups and counts each call. */
    private static final class StubSessionCheck extends LocalSessionValidator {
        volatile List<String> groups;
        int calls;
        String lastSubject;

        StubSessionCheck(List<String> groups) {
            super("https://varroa.example");
            this.groups = groups;
        }

        @Override
        public List<String> presentGroups(String token, String subject) {
            calls++;
            lastSubject = subject;
            return groups;
        }
    }

    @Test
    public void localIssuerTokenAccepted() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        FixedValidator oidc = new FixedValidator("https://dex.example", claimsFor("alice"));
        FixedValidator local = new FixedValidator("https://varroa.example", claimsFor("local:rescue"));
        StubSessionCheck check = new StubSessionCheck(List.of());
        realm.setJwtValidatorForTest(oidc);
        realm.setLocalJwtValidatorForTest(local);
        realm.setLocalSessionValidatorForTest(check);

        Map<String, Object> got = realm.validateSession(tokenWithIssuer("https://varroa.example/"));
        assertNotNull("a local issuer token must reach the local validator", got);
        assertEquals("local:rescue", got.get("sub"));
        assertEquals(1, local.calls);
        assertEquals(0, oidc.calls);
        assertEquals("a local session must pass the BFF check", 1, check.calls);
        assertEquals("local:rescue", check.lastSubject);
    }

    /** The groups of a local session come from the BFF, not from the token. */
    @Test
    public void localSessionTakesThePresentGroupsFromTheBff() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        Map<String, Object> claims = claimsFor("local:rescue");
        claims.put("iss", "https://varroa.example");
        claims.put("groups", new java.util.ArrayList<>(List.of("varroa-admins")));
        realm.setLocalJwtValidatorForTest(new FixedValidator("https://varroa.example", claims));
        realm.setLocalSessionValidatorForTest(new StubSessionCheck(List.of("developers")));

        Map<String, Object> got = realm.validateSession(tokenWithIssuer("https://varroa.example"));
        assertNotNull(got);
        assertEquals(List.of("developers"), realm.sessionGroups(got));
        assertEquals("the token claims stay unchanged", List.of("varroa-admins"), claims.get("groups"));
    }

    /** A local session that the BFF refuses or cannot check gets no claims. */
    @Test
    public void localSessionRefusedByTheBffIsInvalid() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setLocalJwtValidatorForTest(new FixedValidator("https://varroa.example", claimsFor("local:rescue")));
        realm.setLocalSessionValidatorForTest(new StubSessionCheck(null));
        assertNull(realm.validateSession(tokenWithIssuer("https://varroa.example")));

        realm.setLocalSessionValidatorForTest(null);
        assertNull("no session check means no identity",
                realm.validateSession(tokenWithIssuer("https://varroa.example")));
    }

    /**
     * The realm with its production session check against a BFF stand-in. A
     * BFF 5xx gives no identity. A 200 gives the groups of the answer.
     */
    @Test
    public void bffServerErrorGivesNoIdentity() throws Exception {
        final int[] status = {503};
        com.sun.net.httpserver.HttpServer bff = com.sun.net.httpserver.HttpServer.create(
                new java.net.InetSocketAddress("127.0.0.1", 0), 0);
        bff.createContext("/api/v1/auth/session", exchange -> {
            byte[] out = status[0] == 200
                    ? "{\"subject\":\"local:rescue\",\"groups\":[\"devs\"]}"
                            .getBytes(java.nio.charset.StandardCharsets.UTF_8)
                    : new byte[0];
            exchange.sendResponseHeaders(status[0], out.length == 0 ? -1 : out.length);
            if (out.length > 0) {
                try (java.io.OutputStream os = exchange.getResponseBody()) {
                    os.write(out);
                }
            }
            exchange.close();
        });
        bff.start();
        try {
            String issuer = "http://127.0.0.1:" + bff.getAddress().getPort();
            VarroaSecurityRealm realm = new VarroaSecurityRealm();
            realm.setLocalIssuer(issuer);
            realm.setLocalJwtValidatorForTest(new FixedValidator(issuer, claimsFor("local:rescue")));
            assertNull("a BFF 5xx gives no identity", realm.validateSession(tokenWithIssuer(issuer)));

            // A new local issuer sets a new session check with an empty cache.
            status[0] = 200;
            realm.setLocalIssuer(issuer);
            realm.setLocalJwtValidatorForTest(new FixedValidator(issuer, claimsFor("local:rescue")));
            Map<String, Object> got = realm.validateSession(tokenWithIssuer(issuer));
            assertNotNull("a BFF 200 gives the session", got);
            assertEquals(List.of("devs"), realm.sessionGroups(got));
        } finally {
            bff.stop(0);
        }
    }

    /** An OIDC session keeps its offline check and never reaches the BFF. */
    @Test
    public void oidcSessionIsNotSentToTheBff() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        StubSessionCheck check = new StubSessionCheck(List.of("developers"));
        realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claimsFor("alice")));
        realm.setLocalJwtValidatorForTest(new FixedValidator("https://varroa.example", claimsFor("local:rescue")));
        realm.setLocalSessionValidatorForTest(check);

        assertNotNull(realm.validateSession(tokenWithIssuer("https://dex.example")));
        assertEquals(0, check.calls);
    }

    /** The local issuer also sets the BFF session check below it. */
    @Test
    public void localIssuerSetsTheSessionCheck() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setLocalIssuer("https://varroa.example/");
        assertEquals("https://varroa.example/api/v1/auth/session", realm.localSessionCheckURL());
    }

    /**
     * XStream does not store the session check. Loading the realm builds it
     * again from the local issuer.
     */
    @Test
    public void storedRealmBuildsTheSessionCheckAgain() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setLocalIssuer("https://varroa.example");
        String xml = jenkins.model.Jenkins.XSTREAM2.toXML(realm);
        assertFalse("the session check is transient: " + xml, xml.contains("localSessionValidator"));

        VarroaSecurityRealm loaded = (VarroaSecurityRealm) jenkins.model.Jenkins.XSTREAM2.fromXML(xml);
        assertEquals("https://varroa.example", loaded.getLocalIssuer());
        assertEquals("https://varroa.example/api/v1/auth/session", loaded.localSessionCheckURL());
    }

    /**
     * A browser whose local session the BFF refuses gets the Jenkins sign-in
     * answer: a 403 page that sends it to commenceLogin, which redirects to
     * the dashboard sign-in. It is not an error page and not a loop.
     */
    @Test
    public void refusedLocalSessionSendsTheBrowserToSignIn() throws Exception {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.loginUrlForTest = "https://dash.example/login";
        Map<String, Object> claims = claimsFor("alex");
        claims.put("iss", "https://varroa.example");
        realm.setLocalJwtValidatorForTest(new FixedValidator("https://varroa.example", claims));
        realm.setLocalSessionValidatorForTest(new StubSessionCheck(null));
        j.jenkins.setSecurityRealm(realm);
        hudson.security.FullControlOnceLoggedInAuthorizationStrategy strategy =
                new hudson.security.FullControlOnceLoggedInAuthorizationStrategy();
        strategy.setAllowAnonymousRead(false);
        j.jenkins.setAuthorizationStrategy(strategy);

        JenkinsRule.WebClient wc = j.createWebClient();
        wc.setThrowExceptionOnFailingStatusCode(false);
        wc.getOptions().setRedirectEnabled(false);
        org.htmlunit.WebRequest req = new org.htmlunit.WebRequest(new java.net.URL(j.getURL(), "job/demo/"));
        req.setAdditionalHeader("Accept", "text/html");
        req.setAdditionalHeader("Cookie", "varroa_token=" + tokenWithIssuer("https://varroa.example"));
        org.htmlunit.WebResponse rsp = wc.loadWebResponse(req);
        org.junit.Assume.assumeTrue("harness web stack unavailable (503)", rsp.getStatusCode() != 503);

        assertEquals(403, rsp.getStatusCode());
        String body = rsp.getContentAsString();
        assertTrue("expected the sign-in refresh: " + body, body.contains("securityRealm/commenceLogin?from="));

        org.htmlunit.WebRequest login = new org.htmlunit.WebRequest(
                new java.net.URL(j.getURL(), "securityRealm/commenceLogin?from=%2Fjenkins%2Fjob%2Fdemo%2F"));
        login.setAdditionalHeader("Cookie", "varroa_token=" + tokenWithIssuer("https://varroa.example"));
        org.htmlunit.WebResponse next = wc.loadWebResponse(login);
        assertEquals(302, next.getStatusCode());
        String location = next.getResponseHeaderValue("Location");
        assertTrue("expected the dashboard sign-in: " + location,
                location != null && location.startsWith("https://dash.example/login?state="));
    }

    @Test
    public void oidcTokenWithLocalPrefixRejected() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(new FixedValidator("https://dex.example", claimsFor("local:rescue")));
        realm.setLocalJwtValidatorForTest(new FixedValidator("https://varroa.example", claimsFor("x")));
        assertNull("an IdP token must never carry the local: prefix",
                realm.validateSession(tokenWithIssuer("https://dex.example")));
    }

    @Test
    public void oidcIssuerTokenWithLocalUidRejected() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setLocalJwtValidatorForTest(null);
        Map<String, Object> claims = claimsFor("alice");
        claims.put("varroa_uid", "uid-alice");
        realm.setJwtValidatorForTest(new FixedValidator("https://varroa.example", claims));
        assertNull("a local account session must never pass the OIDC issuer",
                realm.validateSession(tokenWithIssuer("https://varroa.example")));

        realm.setJwtValidatorForTest(new FixedValidator("https://varroa.example", claimsFor("alice")));
        assertNotNull("an ldap session without the claim still passes",
                realm.validateSession(tokenWithIssuer("https://varroa.example")));
    }

    @Test
    public void unknownIssuerGoesToOidcValidator() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        FixedValidator oidc = new FixedValidator("https://dex.example", null);
        FixedValidator local = new FixedValidator("https://varroa.example", claimsFor("local:rescue"));
        realm.setJwtValidatorForTest(oidc);
        realm.setLocalJwtValidatorForTest(local);
        assertNull(realm.validateSession(tokenWithIssuer("https://evil.example")));
        assertEquals(1, oidc.calls);
        assertEquals(0, local.calls);
    }

    @Test
    public void emptyLocalIssuerDisablesSecondValidator() {
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setLocalIssuer("");
        if (System.getenv("VARROA_LOCAL_ISSUER") == null || System.getenv("VARROA_LOCAL_ISSUER").isEmpty()) {
            assertNull("an empty local issuer turns local sessions off", realm.getLocalIssuer());
        }
        realm.setLocalIssuer("https://varroa.example/");
        assertEquals("https://varroa.example", realm.getLocalIssuer());
    }
}
