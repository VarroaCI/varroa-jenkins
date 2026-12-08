package org.jenkinsci.plugins.varroamiteauth;

import hudson.FilePath;
import hudson.model.Result;
import hudson.model.TaskListener;
import hudson.slaves.DumbSlave;

import java.util.LinkedHashMap;
import java.util.Map;

import org.jenkinsci.plugins.workflow.cps.CpsFlowDefinition;
import org.jenkinsci.plugins.workflow.job.WorkflowJob;
import org.jenkinsci.plugins.workflow.job.WorkflowRun;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;
import org.jvnet.hudson.test.JenkinsRule;

/** Tests {@code varroaHashFiles} and {@code varroa.hashFiles} on a real agent. */
public class VarroaHashFilesStepTest {

    private static final String A = "92d36e47e600a4fd4718f6227a7460d07ae29106d06f5fb198e551f73e111933";
    private static final String AB = "4a676c313d2d859b373cbf5a4dfee4a764e071aa36f277c6b68837e0c01c3f6c";
    private static final String EMPTY = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";

    @Rule
    public JenkinsRule j = new JenkinsRule();

    @Rule
    public TemporaryFolder tmp = new TemporaryFolder();

    private WorkflowJob job(String name, String script) throws Exception {
        WorkflowJob p = j.jenkins.createProject(WorkflowJob.class, name);
        p.setDefinition(new CpsFlowDefinition(script, true));
        return p;
    }

    @Test
    public void theFixedDigestsTheOrderAndTheChangesOnAnAgent() throws Exception {
        DumbSlave agent = j.createOnlineSlave();
        WorkflowJob p = job("hash", "node('" + agent.getNodeName() + "') {\n"
                + "  deleteDir()\n"
                + "  writeFile file: 'a.txt', text: 'hello\\n'\n"
                + "  echo \"D1=${varroaHashFiles(globs: ['a.txt'])}\"\n"
                + "  echo \"V1=${varroa.hashFiles('a.txt')}\"\n"
                + "  writeFile file: 'b/c.txt', text: 'x'\n"
                + "  echo \"D2=${varroaHashFiles(globs: ['**/*.txt'])}\"\n"
                + "  echo \"D3=${varroaHashFiles(globs: ['b/c.txt', 'a.txt', '*.txt'])}\"\n"
                + "  echo \"V2=${varroa.hashFiles('b/c.txt', 'a.txt')}\"\n"
                + "  echo \"D4=${varroaHashFiles(globs: ['*.lock'])}\"\n"
                + "  writeFile file: 'b/c.txt', text: 'y'\n"
                + "  echo \"D5=${varroaHashFiles(globs: ['**/*.txt'])}\"\n"
                + "}\n");
        WorkflowRun run = j.buildAndAssertSuccess(p);
        j.assertLogContains("D1=" + A, run);
        j.assertLogContains("V1=" + A, run);
        j.assertLogContains("D2=" + AB, run);
        j.assertLogContains("D3=" + AB, run);
        j.assertLogContains("V2=" + AB, run);
        j.assertLogContains("D4=" + EMPTY, run);
        j.assertLogNotContains("D5=" + AB, run);
        j.assertLogContains("D5=", run);
    }

    @Test
    public void aPathChangeChangesTheDigestAndALinkAndATmpDirectoryAreNotRead() throws Exception {
        DumbSlave agent = j.createOnlineSlave();
        WorkflowJob p = job("links", "node('" + agent.getNodeName() + "') {\n"
                + "  echo \"L=${varroaHashFiles(globs: ['**/*.txt'])}\"\n"
                + "}\n");
        FilePath ws = agent.getWorkspaceFor(p);
        ws.child("a.txt").write("hello\n", "UTF-8");
        ws.child("x@tmp/s.txt").write("secret", "UTF-8");
        FilePath outside = new FilePath(agent.getChannel(), tmp.newFolder("outside").getPath());
        outside.child("o.txt").write("outside", "UTF-8");
        ws.child("linked").symlinkTo(outside.getRemote(), TaskListener.NULL);
        ws.child("l.txt").symlinkTo("a.txt", TaskListener.NULL);
        WorkflowRun run = j.buildAndAssertSuccess(p);
        j.assertLogContains("L=" + A, run);

        ws.child("a.txt").delete();
        ws.child("moved/a.txt").write("hello\n", "UTF-8");
        WorkflowRun moved = j.buildAndAssertSuccess(p);
        j.assertLogContains("L=", moved);
        j.assertLogNotContains("L=" + A, moved);
    }

    @Test
    public void eachArgumentErrorAndADirOutsideTheWorkspaceFailTheStep() throws Exception {
        Map<String, String> cases = new LinkedHashMap<>();
        cases.put("varroaHashFiles(glob: ['a.txt'])", "varroa.hashFiles: unknown argument glob");
        cases.put("varroaHashFiles(globs: 'a.txt')", "varroa.hashFiles: globs must be a list of text");
        cases.put("varroaHashFiles(globs: [])", "varroa.hashFiles: globs must have 1 to 20 entries");
        cases.put("varroaHashFiles(globs: ['../a.txt'])", "varroa.hashFiles: a glob is not valid");
        cases.put("varroaHashFiles(globs: ['/etc/*'])", "varroa.hashFiles: a glob is not valid");
        cases.put("varroaHashFiles(globs: ['a\\\\b'])", "varroa.hashFiles: a glob is not valid");
        cases.put("varroaHashFiles(globs: (1..21).collect { \"g${it}\" })",
                "varroa.hashFiles: globs must have 1 to 20 entries");
        cases.put("dir('" + tmp.newFolder("elsewhere").getPath() + "') { varroaHashFiles(globs: ['*']) }",
                "varroa.hashFiles: the current directory is not in the workspace");
        cases.put("varroa.hashFiles(null)", "varroa.hashFiles: globs must be a list of text");
        cases.put("dir('x@tmp') { varroa.hashFiles('*') }",
                "varroa.hashFiles: the current directory is not in the workspace");
        int i = 0;
        for (Map.Entry<String, String> e : cases.entrySet()) {
            WorkflowJob p = job("args-" + i++, "node {\n  " + e.getKey() + "\n  echo 'AFTER'\n}\n");
            WorkflowRun run = j.buildAndAssertStatus(Result.FAILURE, p);
            j.assertLogContains(e.getValue(), run);
            j.assertLogNotContains("AFTER", run);
            j.assertLogNotContains("NullPointerException", run);
        }
    }

    @Test
    public void aCallOutsideANodeIsRefused() throws Exception {
        WorkflowRun run = j.buildAndAssertStatus(Result.FAILURE, job("bare", "varroaHashFiles(globs: ['*'])\n"));
        j.assertLogContains("varroaHashFiles", run);
    }
}
