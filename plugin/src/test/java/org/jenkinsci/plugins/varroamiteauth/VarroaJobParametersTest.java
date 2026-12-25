package org.jenkinsci.plugins.varroamiteauth;

import static org.junit.Assert.*;

import hudson.model.BooleanParameterDefinition;
import hudson.model.ChoiceParameterDefinition;
import hudson.model.FileParameterDefinition;
import hudson.model.FreeStyleProject;
import hudson.model.ParameterDefinition;
import hudson.model.ParameterValue;
import hudson.model.ParametersDefinitionProperty;
import hudson.model.PasswordParameterDefinition;
import hudson.model.StringParameterDefinition;
import hudson.model.StringParameterValue;
import hudson.model.TextParameterDefinition;
import hudson.util.Secret;

import net.sf.json.JSONArray;
import net.sf.json.JSONObject;

import org.junit.ClassRule;
import org.junit.Test;
import org.jvnet.hudson.test.JenkinsRule;
import org.kohsuke.stapler.StaplerRequest2;

import java.util.ArrayList;
import java.util.List;
import java.util.Map;

/**
 * Tests for {@link VarroaJobParameters}: the definitions that the completed
 * event carries, the caps, and the definitions that a start request rebuilds.
 */
public class VarroaJobParametersTest {

    @ClassRule
    public static JenkinsRule j = new JenkinsRule();

    private static List<BuildInputParameter> read(ParameterDefinition... definitions) throws Exception {
        FreeStyleProject job = j.createFreeStyleProject();
        job.addProperty(new ParametersDefinitionProperty(definitions));
        return VarroaJobParameters.definitionsOf(job);
    }

    private static Map<String, ParameterDefinition> rebuilt(List<BuildInputParameter> definitions) {
        JSONArray rows = new JSONArray();
        for (BuildInputParameter definition : definitions) {
            rows.add(definition.toJson());
        }
        return VarroaJobParameters.rebuild(rows);
    }

    @Test
    public void eachKindCarriesItsTypeDefaultAndChoices() throws Exception {
        List<BuildInputParameter> definitions = read(
                new StringParameterDefinition("BRANCH", "main", "The branch."),
                new TextParameterDefinition("NOTES", "a\nb", ""),
                new BooleanParameterDefinition("DRY_RUN", true, ""),
                new ChoiceParameterDefinition("ENV", new String[] {"dev", "prod"}, ""),
                new FileParameterDefinition("UPLOAD", ""));

        assertEquals(List.of("BRANCH", "NOTES", "DRY_RUN", "ENV", "UPLOAD"),
                definitions.stream().map(BuildInputParameter::getName).toList());
        assertEquals(List.of("StringParameterDefinition", "TextParameterDefinition", "BooleanParameterDefinition",
                        "ChoiceParameterDefinition", "FileParameterDefinition"),
                definitions.stream().map(BuildInputParameter::getType).toList());
        assertEquals(List.of("main", "a\nb", "true", "dev", ""),
                definitions.stream().map(BuildInputParameter::getDefaultValue).toList());
        assertEquals("The branch.", definitions.get(0).getDescription());
        assertEquals(List.of("dev", "prod"), definitions.get(3).getChoices());
    }

    @Test
    public void aPasswordDefaultNeverLeavesJenkins() throws Exception {
        List<BuildInputParameter> definitions = read(
                new PasswordParameterDefinition("TOKEN", Secret.fromString("hunter2-default"), "The token."),
                new ThirdPartySecretDefinition("OTHER"));

        assertEquals("PasswordParameterDefinition", definitions.get(0).getType());
        assertEquals("", definitions.get(0).getDefaultValue());
        assertEquals("a definition that names a secret counts as a password",
                "PasswordParameterDefinition", definitions.get(1).getType());
        assertEquals("", definitions.get(1).getDefaultValue());
        for (BuildInputParameter definition : definitions) {
            assertFalse(definition.toJson().toString().contains("hunter2"));
        }
    }

    @Test
    public void aThirdPartyDefinitionIsNeverAskedForItsDefault() throws Exception {
        List<BuildInputParameter> definitions = read(new ThrowingDefinition("REMOTE"));

        assertEquals("ThrowingDefinition", definitions.get(0).getType());
        assertEquals("", definitions.get(0).getDefaultValue());
    }

    @Test
    public void aJobWithNoParametersAnswersAnEmptyList() throws Exception {
        assertTrue(VarroaJobParameters.definitionsOf(j.createFreeStyleProject()).isEmpty());
    }

    @Test
    public void theCapsLeaveOutWholeValuesAndNeverCutOne() throws Exception {
        String longChoice = "c".repeat(VarroaJobParameters.MAX_CHOICE_BYTES + 1);
        List<BuildInputParameter> definitions = read(
                new StringParameterDefinition("n".repeat(VarroaJobParameters.MAX_NAME_BYTES + 1), "", ""),
                new StringParameterDefinition("BIG", "x".repeat(VarroaJobParameters.MAX_DEFAULT_BYTES + 1), ""),
                new ChoiceParameterDefinition("ENV", new String[] {"dev", longChoice, "prod"}, ""));

        assertEquals(List.of("BIG", "ENV"), definitions.stream().map(BuildInputParameter::getName).toList());
        assertEquals("", definitions.get(0).getDefaultValue());
        assertEquals(List.of("dev", "prod"), definitions.get(1).getChoices());

        List<ParameterDefinition> many = new ArrayList<>();
        for (int i = 0; i <= VarroaJobParameters.MAX_DEFINITIONS; i++) {
            many.add(new StringParameterDefinition("P" + i, "", ""));
        }
        assertEquals(VarroaJobParameters.MAX_DEFINITIONS, read(many.toArray(new ParameterDefinition[0])).size());

        List<ParameterDefinition> large = new ArrayList<>();
        for (int i = 0; i < 20; i++) {
            large.add(new StringParameterDefinition("L" + i, "x".repeat(VarroaJobParameters.MAX_DEFAULT_BYTES), ""));
        }
        int total = 0;
        for (BuildInputParameter definition : read(large.toArray(new ParameterDefinition[0]))) {
            total += definition.toJson().toString().length();
        }
        assertTrue("got " + total, total > 0 && total <= VarroaJobParameters.MAX_TOTAL_BYTES);
    }

    @Test
    public void aRebuiltDefinitionBindsLikeTheOneOfTheJob() throws Exception {
        Map<String, ParameterDefinition> definitions = rebuilt(read(
                new StringParameterDefinition("BRANCH", "main", ""),
                new TextParameterDefinition("NOTES", "", ""),
                new BooleanParameterDefinition("DRY_RUN", true, ""),
                new ChoiceParameterDefinition("ENV", new String[] {"dev", "prod"}, ""),
                new PasswordParameterDefinition("TOKEN", Secret.fromString("s"), ""),
                new FileParameterDefinition("UPLOAD", ""),
                new ThrowingDefinition("REMOTE")));

        assertEquals(StringParameterDefinition.class, definitions.get("BRANCH").getClass());
        assertEquals(TextParameterDefinition.class, definitions.get("NOTES").getClass());
        assertEquals(BooleanParameterDefinition.class, definitions.get("DRY_RUN").getClass());
        assertEquals(PasswordParameterDefinition.class, definitions.get("TOKEN").getClass());
        assertEquals("no start request carries a file", null, definitions.get("UPLOAD"));
        assertEquals("an unknown type binds as a string",
                StringParameterDefinition.class, definitions.get("REMOTE").getClass());
        assertEquals(List.of("dev", "prod"), ((ChoiceParameterDefinition) definitions.get("ENV")).getChoices());
    }

    @Test
    public void aMalformedRowIsLeftOut() {
        assertTrue(VarroaJobParameters.rebuild(null).isEmpty());
        assertTrue(VarroaJobParameters.rebuild(JSONArray.fromObject("[\"x\",{\"type\":\"ChoiceParameterDefinition\"}]"))
                .isEmpty());
        assertEquals("a choice with no list binds as a string", StringParameterDefinition.class,
                VarroaJobParameters.rebuild(JSONArray.fromObject(
                        "[{\"name\":\"ENV\",\"type\":\"ChoiceParameterDefinition\"}]")).get("ENV").getClass());
    }

    /** A definition of another plugin whose class name says that it holds a secret. */
    private static final class ThirdPartySecretDefinition extends ThrowingDefinition {
        private static final long serialVersionUID = 1L;

        ThirdPartySecretDefinition(String name) {
            super(name);
        }
    }

    /** A definition of another plugin whose default value must never be computed. */
    private static class ThrowingDefinition extends ParameterDefinition {
        private static final long serialVersionUID = 1L;

        ThrowingDefinition(String name) {
            super(name);
        }

        @Override
        public ParameterValue getDefaultParameterValue() {
            throw new AssertionError("the default value of another plugin was read");
        }

        @Override
        public ParameterValue createValue(StaplerRequest2 req, JSONObject jo) {
            return new StringParameterValue(getName(), jo.getString("value"));
        }

        @Override
        public ParameterValue createValue(StaplerRequest2 req) {
            return null;
        }
    }
}
