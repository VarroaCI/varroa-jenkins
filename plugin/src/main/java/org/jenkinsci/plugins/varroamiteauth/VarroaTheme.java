package org.jenkinsci.plugins.varroamiteauth;

import hudson.Extension;
import jenkins.model.GlobalConfiguration;
import org.jenkinsci.Symbol;
import org.kohsuke.stapler.DataBoundSetter;

/**
 * Turns the Varroa theme for the Jenkins web UI on or off. JCasC symbol
 * {@code varroaTheme}, key {@code enabled}, under {@code unclassified}.
 *
 * <p>The class has no config page and writes nothing to disk. JCasC sets the
 * value at each start. A reload applies only the keys it contains, so a bundle
 * without the key leaves the value unchanged until the next start.
 */
@Extension
@Symbol("varroaTheme")
public class VarroaTheme extends GlobalConfiguration {

    private volatile boolean enabled;

    /** Returns the singleton instance. */
    public static VarroaTheme get() {
        return GlobalConfiguration.all().get(VarroaTheme.class);
    }

    public boolean isEnabled() {
        return enabled;
    }

    @DataBoundSetter
    public void setEnabled(boolean enabled) {
        this.enabled = enabled;
    }
}
