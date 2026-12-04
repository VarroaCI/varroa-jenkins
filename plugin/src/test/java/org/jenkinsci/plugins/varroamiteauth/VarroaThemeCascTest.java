package org.jenkinsci.plugins.varroamiteauth;

import static org.hamcrest.MatcherAssert.assertThat;
import static org.hamcrest.Matchers.containsString;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import io.jenkins.plugins.casc.ConfigurationAsCode;
import io.jenkins.plugins.casc.ConfigurationContext;
import io.jenkins.plugins.casc.ConfiguratorRegistry;
import io.jenkins.plugins.casc.misc.ConfiguredWithCode;
import io.jenkins.plugins.casc.misc.JenkinsConfiguredWithCodeRule;
import io.jenkins.plugins.casc.misc.Util;
import io.jenkins.plugins.casc.model.CNode;
import io.jenkins.plugins.casc.yaml.YamlSource;
import java.io.InputStream;
import org.htmlunit.html.HtmlPage;
import org.junit.Rule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;

/**
 * JCasC tests for {@link VarroaTheme} (symbol {@code varroaTheme}). The
 * theme key is read at each start and at each reload.
 */
public class VarroaThemeCascTest {

    private static final String THEME_CSS_SUFFIX = "/plugin/varroa-mite-auth/varroa-theme.css";

    @Rule
    public JenkinsConfiguredWithCodeRule j = new JenkinsConfiguredWithCodeRule();

    @Test
    @ConfiguredWithCode("varroa-theme.yml")
    public void jcascTurnsTheThemeOn() {
        assertTrue(VarroaTheme.get().isEnabled());
    }

    @Test
    @ConfiguredWithCode("varroa-theme.yml")
    public void jcascExportsTheThemeKey() throws Exception {
        ConfigurationContext context = new ConfigurationContext(ConfiguratorRegistry.get());
        CNode node = Util.getUnclassifiedRoot(context).get("varroaTheme");
        assertNotNull("JCasC must export a varroaTheme node", node);
        assertThat(Util.toYamlString(node), containsString("enabled: true"));
    }

    @Test
    public void themeIsOffWithoutTheKey() {
        assertFalse(VarroaTheme.get().isEnabled());
    }

    @Test
    public void liveReloadLinksTheThemeWithoutRestart() throws Exception {
        HtmlPage before = j.createWebClient().goTo("");
        assertNull("the theme sheet must be absent before the reload",
                before.querySelector("link[href$='" + THEME_CSS_SUFFIX + "']"));

        try (InputStream in = getClass().getResourceAsStream("varroa-theme.yml")) {
            assertNotNull("the test resource must exist", in);
            ConfigurationAsCode.get().configureWith(YamlSource.of(in));
        }

        HtmlPage after = j.createWebClient().goTo("");
        assertNotNull("the theme sheet must link after the reload",
                after.querySelector("link[href$='" + THEME_CSS_SUFFIX + "']"));
    }
}
