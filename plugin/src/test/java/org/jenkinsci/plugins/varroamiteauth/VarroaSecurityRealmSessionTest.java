package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.*;

import org.acegisecurity.Authentication;
import org.acegisecurity.context.SecurityContextHolder;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

import java.util.HashMap;
import java.util.List;
import java.util.Map;

/**
 * The varroa_token cookie alone sets the identity of a browser request.
 *
 * Jenkins stores the cookie identity in the HTTP session at the end of each
 * request. The user seed check of Jenkins core removes that stored identity
 * on the next request, because the realm writes no session seed. These tests
 * drive the realm filter with one session and prove that an expired cookie or
 * a missing cookie gets no identity from the session.
 */
public class VarroaSecurityRealmSessionTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    /** Accepts only the token "valid", as an expired token fails validation. */
    private static final class OneTokenValidator extends JWTValidator {
        private final Map<String, Object> claims;

        OneTokenValidator(Map<String, Object> claims) {
            super("https://dex.example", "varroa");
            this.claims = claims;
        }

        @Override
        public Map<String, Object> validate(String token) {
            return "valid".equals(token) ? claims : null;
        }
    }

    private static Object defaultValue(Class<?> type) {
        if (type == boolean.class) return false;
        if (type == int.class) return 0;
        if (type == long.class) return 0L;
        return null;
    }

    /** An HTTP session that keeps its attributes in the given map. */
    private static jakarta.servlet.http.HttpSession session(Map<String, Object> attributes) {
        java.lang.reflect.InvocationHandler h = (proxy, method, args) -> {
            switch (method.getName()) {
                case "getAttribute":
                    return attributes.get((String) args[0]);
                case "setAttribute":
                    if (args[1] == null) {
                        attributes.remove((String) args[0]);
                    } else {
                        attributes.put((String) args[0], args[1]);
                    }
                    return null;
                case "removeAttribute":
                    attributes.remove((String) args[0]);
                    return null;
                case "getId":
                    return "session-1";
                case "getAttributeNames":
                    return java.util.Collections.enumeration(attributes.keySet());
                default:
                    return defaultValue(method.getReturnType());
            }
        };
        return (jakarta.servlet.http.HttpSession) java.lang.reflect.Proxy.newProxyInstance(
                VarroaSecurityRealmSessionTest.class.getClassLoader(),
                new Class<?>[]{jakarta.servlet.http.HttpSession.class}, h);
    }

    /** A request with an optional varroa_token cookie, an Accept header, and the session. */
    private static jakarta.servlet.http.HttpServletRequest request(
            String token, String accept, jakarta.servlet.http.HttpSession session) {
        jakarta.servlet.http.Cookie[] cookies = token == null ? null
                : new jakarta.servlet.http.Cookie[]{new jakarta.servlet.http.Cookie("varroa_token", token)};
        java.lang.reflect.InvocationHandler h = (proxy, method, args) -> {
            switch (method.getName()) {
                case "getRequestURI":
                    return "/job/demo/api/json";
                case "getCookies":
                    return cookies;
                case "getHeader":
                    return "Accept".equalsIgnoreCase((String) args[0]) ? accept : null;
                case "getSession":
                    return session;
                default:
                    return defaultValue(method.getReturnType());
            }
        };
        return (jakarta.servlet.http.HttpServletRequest) java.lang.reflect.Proxy.newProxyInstance(
                VarroaSecurityRealmSessionTest.class.getClassLoader(),
                new Class<?>[]{jakarta.servlet.http.HttpServletRequest.class}, h);
    }

    private static jakarta.servlet.http.HttpServletResponse response() {
        java.lang.reflect.InvocationHandler h = (proxy, method, args) -> defaultValue(method.getReturnType());
        return (jakarta.servlet.http.HttpServletResponse) java.lang.reflect.Proxy.newProxyInstance(
                VarroaSecurityRealmSessionTest.class.getClassLoader(),
                new Class<?>[]{jakarta.servlet.http.HttpServletResponse.class}, h);
    }

    /** Sends one request through the filter and returns the identity that the chain sees. */
    private static Authentication send(jakarta.servlet.Filter filter, jakarta.servlet.http.HttpServletRequest req)
            throws Exception {
        final Authentication[] seen = new Authentication[1];
        SecurityContextHolder.clearContext();
        filter.doFilter(req, response(), (r, s) -> seen[0] = SecurityContextHolder.getContext().getAuthentication());
        SecurityContextHolder.clearContext();
        return seen[0];
    }

    private jakarta.servlet.Filter filter() throws Exception {
        Map<String, Object> claims = new HashMap<>();
        claims.put("sub", "alice-sub");
        claims.put("preferred_username", "alice");
        claims.put("name", "Alice");
        claims.put("groups", new java.util.ArrayList<>(List.of("admins")));
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setJwtValidatorForTest(new OneTokenValidator(claims));
        j.jenkins.setSecurityRealm(realm);
        return realm.createFilter(new jakarta.servlet.FilterConfig() {
            public String getFilterName() { return "test"; }
            public jakarta.servlet.ServletContext getServletContext() { return null; }
            public String getInitParameter(String name) { return null; }
            public java.util.Enumeration<String> getInitParameterNames() {
                return java.util.Collections.emptyEnumeration();
            }
        });
    }

    private static boolean holdsAdmins(Authentication a) {
        return a != null && java.util.Arrays.stream(a.getAuthorities())
                .anyMatch(g -> "admins".equals(g.getAuthority()));
    }

    @Test
    public void expiredCookieGetsNoIdentityFromTheSession() throws Exception {
        jakarta.servlet.Filter filter = filter();
        Map<String, Object> attributes = new HashMap<>();
        jakarta.servlet.http.HttpSession session = session(attributes);

        Authentication valid = send(filter, request("valid", "text/html", session));
        assertEquals("alice", valid.getName());
        assertTrue("the session must hold the cookie identity", attributes.containsKey("SPRING_SECURITY_CONTEXT"));

        Authentication expired = send(filter, request("expired", "text/html", session));
        assertNotNull(expired);
        assertEquals("anonymous", expired.getName());
        assertFalse(holdsAdmins(expired));
    }

    @Test
    public void missingCookieGetsNoIdentityFromTheSession() throws Exception {
        jakarta.servlet.Filter filter = filter();
        jakarta.servlet.http.HttpSession session = session(new HashMap<>());

        assertEquals("alice", send(filter, request("valid", "application/json", session)).getName());

        Authentication none = send(filter, request(null, "application/json", session));
        assertNotNull(none);
        assertEquals("anonymous", none.getName());
        assertFalse(holdsAdmins(none));
    }

    /** Answers the groups that a test sets, as the BFF answers the present groups. */
    private static final class SwitchableSessionCheck extends LocalSessionValidator {
        volatile List<String> groups;

        SwitchableSessionCheck(List<String> groups) {
            super("https://varroa.example");
            this.groups = groups;
        }

        @Override
        public List<String> presentGroups(String token, String subject) {
            return groups;
        }
    }

    /** A token whose unverified iss is the local issuer. */
    private static String localToken() {
        String payload = "{\"iss\":\"https://varroa.example\"}";
        return "e30." + java.util.Base64.getUrlEncoder().withoutPadding()
                .encodeToString(payload.getBytes(java.nio.charset.StandardCharsets.UTF_8)) + ".c2ln";
    }

    private jakarta.servlet.Filter localFilter(SwitchableSessionCheck check) throws Exception {
        Map<String, Object> claims = new HashMap<>();
        claims.put("iss", "https://varroa.example");
        claims.put("sub", "local:alex");
        claims.put("preferred_username", "local:alex");
        claims.put("groups", new java.util.ArrayList<>(List.of("admins")));
        VarroaSecurityRealm realm = new VarroaSecurityRealm();
        realm.setLocalJwtValidatorForTest(new JWTValidator("https://varroa.example", "varroa") {
            @Override
            public Map<String, Object> validate(String token) {
                return claims;
            }
        });
        realm.setLocalSessionValidatorForTest(check);
        j.jenkins.setSecurityRealm(realm);
        return realm.createFilter(new jakarta.servlet.FilterConfig() {
            public String getFilterName() { return "test"; }
            public jakarta.servlet.ServletContext getServletContext() { return null; }
            public String getInitParameter(String name) { return null; }
            public java.util.Enumeration<String> getInitParameterNames() {
                return java.util.Collections.emptyEnumeration();
            }
        });
    }

    /**
     * After the BFF refuses a local session, the same cookie and the same
     * HTTP session get no identity: the session does not keep the identity
     * of the last accepted request.
     */
    @Test
    public void refusedLocalSessionGetsNoIdentityFromTheSession() throws Exception {
        SwitchableSessionCheck check = new SwitchableSessionCheck(List.of("admins"));
        jakarta.servlet.Filter filter = localFilter(check);
        Map<String, Object> attributes = new HashMap<>();
        jakarta.servlet.http.HttpSession session = session(attributes);

        Authentication live = send(filter, request(localToken(), "text/html", session));
        assertEquals("local:alex", live.getName());
        assertTrue(holdsAdmins(live));

        check.groups = null;
        Authentication deleted = send(filter, request(localToken(), "text/html", session));
        assertNotNull(deleted);
        assertEquals("anonymous", deleted.getName());
        assertFalse(holdsAdmins(deleted));
    }

    /** A demoted local account loses the group on its next checked request. */
    @Test
    public void demotedLocalSessionLosesTheGroup() throws Exception {
        SwitchableSessionCheck check = new SwitchableSessionCheck(List.of("admins"));
        jakarta.servlet.Filter filter = localFilter(check);
        jakarta.servlet.http.HttpSession session = session(new HashMap<>());

        assertTrue(holdsAdmins(send(filter, request(localToken(), "application/json", session))));

        check.groups = List.of("developers");
        Authentication demoted = send(filter, request(localToken(), "application/json", session));
        assertEquals("local:alex", demoted.getName());
        assertFalse(holdsAdmins(demoted));
    }

    /**
     * With the user seed check off, the stored identity survives. This proves
     * that the two tests above depend on that check, and that they would see
     * a stored identity.
     */
    @Test
    public void storedIdentitySurvivesWithoutTheSeedCheck() throws Exception {
        jakarta.servlet.Filter filter = filter();
        jakarta.servlet.http.HttpSession session = session(new HashMap<>());
        boolean saved = jenkins.security.seed.UserSeedProperty.DISABLE_USER_SEED;
        try {
            jenkins.security.seed.UserSeedProperty.DISABLE_USER_SEED = true;
            send(filter, request("valid", "application/json", session));
            Authentication expired = send(filter, request("expired", "application/json", session));
            assertEquals("alice", expired.getName());
            assertTrue(holdsAdmins(expired));
        } finally {
            jenkins.security.seed.UserSeedProperty.DISABLE_USER_SEED = saved;
        }
    }
}
