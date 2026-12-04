package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;

import hudson.ExtensionList;
import hudson.model.User;
import hudson.security.ACL;
import hudson.security.ACLContext;
import jenkins.model.Jenkins;
import java.util.ArrayList;
import java.util.List;
import org.htmlunit.html.DomElement;
import org.htmlunit.html.HtmlPage;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken;
import org.springframework.security.core.Authentication;
import org.springframework.security.core.authority.SimpleGrantedAuthority;

/**
 * Tests for the {@link VarroaBannerDecorator} identity getters. The decorator reads identity
 * from {@code Jenkins.getAuthentication2()} (Spring Security), so the tests drive the Spring
 * security context via {@link ACL#as2} rather than poking the acegi shim.
 */
public class VarroaBannerDecoratorTest {

    @Rule
    public JenkinsRule j = new JenkinsRule();

    private static Authentication authFor(String id, String... authorities) {
        List<SimpleGrantedAuthority> granted = new ArrayList<>();
        for (String a : authorities) {
            granted.add(new SimpleGrantedAuthority(a));
        }
        return new UsernamePasswordAuthenticationToken(id, "", granted);
    }

    /**
     * getCurrentUserName returns the full name when set, the id when the full name is blank,
     * and "" when no user is in context.
     */
    @Test
    public void getCurrentUserNameReturnsFullNameOrIdOrEmpty() throws Exception {
        VarroaBannerDecorator decorator = new VarroaBannerDecorator();

        // Anonymous — no current user (the default JenkinsRule context is SYSTEM, so
        // impersonate the anonymous principal to exercise the unauthenticated path).
        try (ACLContext ignored = ACL.as2(Jenkins.ANONYMOUS2)) {
            assertEquals("", decorator.getCurrentUserId());
            assertEquals("", decorator.getCurrentUserName());
        }

        User alice = User.getById("alice", true);
        alice.setFullName("Alice Smith");

        try (ACLContext ignored = ACL.as2(authFor("alice", "authenticated"))) {
            assertEquals("alice", decorator.getCurrentUserId());
            assertEquals("Alice Smith", decorator.getCurrentUserName());

            alice.setFullName("");
            assertEquals("alice", decorator.getCurrentUserName());

            alice.setFullName(null);
            assertEquals("alice", decorator.getCurrentUserName());
        }
    }

    /**
     * getCurrentUserGroups excludes the authenticated/anonymous literals and any ROLE:*
     * authority, de-duplicating while preserving order.
     */
    @Test
    public void getCurrentUserGroupsExcludesSystemAuthorities() {
        VarroaBannerDecorator decorator = new VarroaBannerDecorator();

        try (ACLContext ignored = ACL.as2(authFor("bob",
                "authenticated", "anonymous", "ROLE:varroa:system-mite", "ROLE:jenkins-admin",
                "team-ops", "tenant-dev", "everyone", "team-ops"))) {
            assertEquals("team-ops,tenant-dev,everyone", decorator.getCurrentUserGroups());
        }
    }

    /**
     * getCurrentUserRole degrades to "" when the active authorization strategy is not
     * role-strategy (the default JenkinsRule strategy / role-strategy not on the classpath).
     */
    @Test
    public void getCurrentUserRoleReturnsEmptyWhenNotRoleStrategy() {
        VarroaBannerDecorator decorator = new VarroaBannerDecorator();

        try (ACLContext ignored = ACL.as2(authFor("carol", "authenticated"))) {
            assertEquals("", decorator.getCurrentUserRole());
        }
    }

    /** getCurrentUserEmail returns "" when no user is in context. */
    @Test
    public void getCurrentUserEmailReturnsEmptyWhenNoUser() {
        VarroaBannerDecorator decorator = new VarroaBannerDecorator();
        try (ACLContext ignored = ACL.as2(Jenkins.ANONYMOUS2)) {
            assertEquals("", decorator.getCurrentUserEmail());
        }
    }

    /**
     * The crumb getters never throw off a request thread: the value is "" (no current request)
     * and the field name resolves without error.
     */
    @Test
    public void crumbGettersAreSafeOffRequestThread() {
        VarroaBannerDecorator decorator = new VarroaBannerDecorator();

        assertEquals("", decorator.getCrumbValue());
        assertNotNull(decorator.getCrumbFieldName());
    }

    /**
     * Regression for #533: role-strategy's RoleType lives in the
     * com.synopsys.arc package (unlike RoleMap/Role, which are under
     * com.michelin.cio); resolving it from the wrong package made the
     * reflective lookup throw and the banner role render empty for everyone.
     */
    @Test
    public void getCurrentUserRoleResolvesRoleViaRoleStrategy() throws Exception {
        com.michelin.cio.hudson.plugins.rolestrategy.Role role =
            new com.michelin.cio.hudson.plugins.rolestrategy.Role(
                "varroa:admin",
                java.util.regex.Pattern.compile(".*"),
                java.util.Set.of(Jenkins.ADMINISTER),
                "regression role");
        com.michelin.cio.hudson.plugins.rolestrategy.RoleMap roleMap =
            new com.michelin.cio.hudson.plugins.rolestrategy.RoleMap(new java.util.TreeMap<>());
        roleMap.addRole(role);
        roleMap.assignRole(role, "alice");
        j.jenkins.setAuthorizationStrategy(
            new com.michelin.cio.hudson.plugins.rolestrategy.RoleBasedAuthorizationStrategy(
                java.util.Map.of(
                    com.michelin.cio.hudson.plugins.rolestrategy.RoleBasedAuthorizationStrategy.GLOBAL,
                    roleMap)));
        User.getById("alice", true);

        VarroaBannerDecorator decorator = new VarroaBannerDecorator();
        try (ACLContext ignored = ACL.as2(authFor("alice", "authenticated"))) {
            assertEquals("Admin", decorator.getCurrentUserRole());
        }
    }

    /**
     * isHeadless() reads the same environment variable, with the same "true"
     * comparison, as {@link VarroaHeadlessFilter} (task 6.1). VARROA_HEADLESS
     * is unset in the test process, so the unoverridden read matches the
     * filter's default of "not headless".
     */
    @Test
    public void isHeadlessReadsSameEnvVarAsHeadlessFilter() {
        VarroaBannerDecorator decorator = new VarroaBannerDecorator();
        assertFalse(decorator.isHeadless());

        decorator.headlessForTest = Boolean.TRUE;
        assertTrue(decorator.isHeadless());

        decorator.headlessForTest = Boolean.FALSE;
        assertFalse(decorator.isHeadless());
    }

    /**
     * header.jelly emits data-headless beside the existing data-user-*
     * attributes, and the value survives the page's escape-by-default rule
     * (task 6.2).
     */
    @Test
    public void headerJellyEmitsAndEscapesDataHeadlessAttribute() throws Exception {
        VarroaBannerDecorator decorator = ExtensionList.lookupSingleton(VarroaBannerDecorator.class);
        decorator.bannerConfigURLForTest = "?controller=c1&namespace=ns1";
        decorator.headlessForTest = Boolean.TRUE;
        try {
            JenkinsRule.WebClient wc = j.createWebClient();
            HtmlPage page = wc.goTo("");
            DomElement script = page.querySelector("script[data-varroa-config]");
            assertNotNull("the banner script element must render", script);
            assertEquals("true", script.getAttribute("data-headless"));
        } finally {
            decorator.bannerConfigURLForTest = null;
            decorator.headlessForTest = null;
        }
    }

    /**
     * header.jelly renders data-headless="false" for an ordinary controller,
     * and the value round-trips through the same escape-by-default rule.
     */
    @Test
    public void headerJellyEmitsDataHeadlessFalseForOrdinaryController() throws Exception {
        VarroaBannerDecorator decorator = ExtensionList.lookupSingleton(VarroaBannerDecorator.class);
        decorator.bannerConfigURLForTest = "?controller=c1&namespace=ns1";
        decorator.headlessForTest = Boolean.FALSE;
        try {
            JenkinsRule.WebClient wc = j.createWebClient();
            HtmlPage page = wc.goTo("");
            DomElement script = page.querySelector("script[data-varroa-config]");
            assertNotNull("the banner script element must render", script);
            assertEquals("false", script.getAttribute("data-headless"));
        } finally {
            decorator.bannerConfigURLForTest = null;
            decorator.headlessForTest = null;
        }
    }

    /**
     * banner.js renders the audited break-glass marker when data-headless is
     * "true", and renders nothing extra otherwise (task 6.3).
     */
    @Test
    public void bannerJsRendersBreakGlassMarkerOnlyWhenHeadless() throws Exception {
        VarroaBannerDecorator decorator = ExtensionList.lookupSingleton(VarroaBannerDecorator.class);
        decorator.bannerConfigURLForTest = "?controller=c1&namespace=ns1";
        try {
            decorator.headlessForTest = Boolean.TRUE;
            JenkinsRule.WebClient wc = j.createWebClient();
            HtmlPage page = wc.goTo("");
            DomElement marker = page.getElementById("varroa-breakglass-marker");
            assertNotNull("the break-glass marker must render for a headless controller", marker);
            assertEquals("Break-glass session — audited", marker.getTextContent());

            decorator.headlessForTest = Boolean.FALSE;
            JenkinsRule.WebClient wc2 = j.createWebClient();
            HtmlPage page2 = wc2.goTo("");
            assertNull("the marker must not render for an ordinary controller",
                    page2.getElementById("varroa-breakglass-marker"));
        } finally {
            decorator.bannerConfigURLForTest = null;
            decorator.headlessForTest = null;
        }
    }

    /**
     * header.jelly always links the token sheet, and links the bar sheet and
     * the banner script only when the banner is configured.
     */
    @Test
    public void headerJellyLinksTokensAndBarStylesheets() throws Exception {
        VarroaBannerDecorator decorator = ExtensionList.lookupSingleton(VarroaBannerDecorator.class);
        decorator.bannerConfigURLForTest = null;
        try {
            HtmlPage plain = j.createWebClient().goTo("");
            assertNotNull("the token sheet links on every page",
                    plain.querySelector("link[href$='/plugin/varroa-mite-auth/varroa-tokens.css']"));
            assertNull("the bar sheet needs a configured banner",
                    plain.querySelector("link[href$='/plugin/varroa-mite-auth/varroa-bar.css']"));
            assertNull(plain.querySelector("script[data-varroa-config]"));

            decorator.bannerConfigURLForTest = "?controller=c1&namespace=ns1";
            HtmlPage banner = j.createWebClient().goTo("");
            assertNotNull(banner.querySelector("link[href$='/plugin/varroa-mite-auth/varroa-bar.css']"));
            DomElement script = banner.querySelector("script[data-varroa-config]");
            assertNotNull(script);
            assertTrue("the script loads from the resource root",
                    script.getAttribute("src").endsWith("/plugin/varroa-mite-auth/banner.js"));
        } finally {
            decorator.bannerConfigURLForTest = null;
        }
    }

    /**
     * banner.js inserts the bar as the previous sibling of #page-header and
     * leaves the header without a style attribute.
     */
    @Test
    public void bannerJsInsertsNavBeforePageHeaderWithoutStylingIt() throws Exception {
        VarroaBannerDecorator decorator = ExtensionList.lookupSingleton(VarroaBannerDecorator.class);
        decorator.bannerConfigURLForTest = "?controller=c1&namespace=ns1";
        try {
            HtmlPage page = j.createWebClient().goTo("");
            DomElement bar = page.getElementById("varroa-banner");
            assertNotNull("the bar must render", bar);
            assertEquals("nav", bar.getTagName());
            assertEquals("Varroa", bar.getAttribute("aria-label"));
            DomElement header = page.getElementById("page-header");
            assertNotNull("the page must have a header", header);
            assertFalse("banner.js must not style the Jenkins header", header.hasAttribute("style"));
            assertSame(header, bar.getNextElementSibling());
        } finally {
            decorator.bannerConfigURLForTest = null;
        }
    }

    /**
     * header.jelly links the theme sheet and loads the scheme script only when
     * the Varroa theme is on. The token sheet links on every page either way.
     */
    @Test
    public void headerJellyLinksThemeOnlyWhenEnabled() throws Exception {
        VarroaTheme theme = VarroaTheme.get();
        try {
            theme.setEnabled(false);
            HtmlPage off = j.createWebClient().goTo("");
            assertNull(off.querySelector("link[href$='/plugin/varroa-mite-auth/varroa-theme.css']"));
            assertNull(off.querySelector("script[src$='/plugin/varroa-mite-auth/varroa-scheme.js']"));
            assertNull(off.getDocumentElement().getAttributeNode("data-varroa-scheme"));
            assertNotNull(off.querySelector("link[href$='/plugin/varroa-mite-auth/varroa-tokens.css']"));

            theme.setEnabled(true);
            HtmlPage on = j.createWebClient().goTo("");
            assertNotNull(on.querySelector("link[href$='/plugin/varroa-mite-auth/varroa-theme.css']"));
            assertNotNull(on.querySelector("script[src$='/plugin/varroa-mite-auth/varroa-scheme.js']"));
            assertNotNull(on.querySelector("link[href$='/plugin/varroa-mite-auth/varroa-tokens.css']"));
        } finally {
            theme.setEnabled(false);
        }
    }

    /**
     * header.jelly passes the varroa-theme cookie to the scheme script. A value
     * other than light or dark passes an empty preference.
     */
    @Test
    public void headerJellyEmitsSchemePreferenceFromCookie() throws Exception {
        VarroaTheme theme = VarroaTheme.get();
        theme.setEnabled(true);
        try {
            JenkinsRule.WebClient wc = j.createWebClient();
            wc.getCookieManager().addCookie(
                    new org.htmlunit.util.Cookie(j.getURL().getHost(), "varroa-theme", "dark", "/", null, false));
            HtmlPage dark = wc.goTo("");
            DomElement script = dark.querySelector("script[src$='/plugin/varroa-mite-auth/varroa-scheme.js']");
            assertNotNull(script);
            assertEquals("dark", script.getAttribute("data-varroa-scheme-pref"));
            assertEquals("dark", dark.getDocumentElement().getAttribute("data-varroa-scheme"));

            JenkinsRule.WebClient bogus = j.createWebClient();
            bogus.getCookieManager().addCookie(
                    new org.htmlunit.util.Cookie(j.getURL().getHost(), "varroa-theme", "purple", "/", null, false));
            HtmlPage other = bogus.goTo("");
            DomElement otherScript = other.querySelector("script[src$='/plugin/varroa-mite-auth/varroa-scheme.js']");
            assertNotNull(otherScript);
            assertEquals("", otherScript.getAttribute("data-varroa-scheme-pref"));
            String scheme = other.getDocumentElement().getAttribute("data-varroa-scheme");
            assertTrue("the browser setting picks light or dark", "light".equals(scheme) || "dark".equals(scheme));
        } finally {
            theme.setEnabled(false);
        }
    }

    /** The plugin stylesheets and scripts are served with their own media types. */
    @Test
    public void pluginStylesheetsServeAsCss() throws Exception {
        JenkinsRule.WebClient wc = j.createWebClient();
        wc.goTo("plugin/varroa-mite-auth/varroa-tokens.css", "text/css");
        wc.goTo("plugin/varroa-mite-auth/varroa-bar.css", "text/css");
        wc.goTo("plugin/varroa-mite-auth/varroa-theme.css", "text/css");
        wc.goTo("plugin/varroa-mite-auth/banner.js", "text/javascript");
        wc.goTo("plugin/varroa-mite-auth/varroa-scheme.js", "text/javascript");
    }
}
