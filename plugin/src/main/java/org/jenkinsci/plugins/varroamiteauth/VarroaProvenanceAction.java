package org.jenkinsci.plugins.varroamiteauth;

import hudson.model.InvisibleAction;

/**
 * Keeps the cause of an unknown build class in the build record.
 *
 * <p>The {@code run.provenance} event carries the class and no cause. This
 * action moves with the build record, so a process that resumes the build
 * can still name the cause. It holds a code and no value of the job
 * configuration.
 */
public final class VarroaProvenanceAction extends InvisibleAction {

    /** The cause of an unknown class. The build record holds the name of a constant, so no name can change. */
    public enum Code {
        /** The class is known. */
        NONE,
        /** The class of the branch source is not on the proven list. */
        SOURCE_NOT_PROVEN,
        /** The class of the head is not on the proven list of its source. */
        HEAD_NOT_PROVEN,
        /** The SCM has no single remote with a literal URL and a literal name. */
        SCM_REMOTE,
        /** The remote has a refspec. */
        SCM_REFSPEC,
        /** The SCM has no single branch entry that can name only a branch of the remote. */
        SCM_BRANCH,
        /** An extension of the SCM can select or merge another commit. */
        SCM_EXTENSION,
        /** The SCM is not a {@code GitSCM}. */
        SCM_TYPE,
        /** The job or its definition has another type. */
        JOB_TYPE,
        /** The read of the job had an error. */
        READ_FAILED
    }

    private static final String REMEDY = ", so use a branch job or a simpler SCM configuration.";

    private final Code code;

    VarroaProvenanceAction(Code code) {
        this.code = code;
    }

    /** Answers the code. A record with a code that this version does not know answers {@link Code#READ_FAILED}. */
    public Code getCode() {
        return code == null ? Code.READ_FAILED : code;
    }

    /** Answers one sentence for a person. No sentence holds a value of the job configuration. */
    public static String text(Code code) {
        switch (code) {
            case NONE:
                return "Varroa knows the class of the build.";
            case SOURCE_NOT_PROVEN:
                return "Varroa cannot prove the origin of a build from this type of branch source.";
            case HEAD_NOT_PROVEN:
                return "Varroa cannot prove the origin of a build of this type of branch or change request.";
            case SCM_REMOTE:
                return "The job does not have exactly one remote with a fixed URL and a fixed name" + REMEDY;
            case SCM_REFSPEC:
                return "The remote of the job has its own refspec" + REMEDY;
            case SCM_BRANCH:
                return "The job does not have exactly one fixed branch name" + REMEDY;
            case SCM_EXTENSION:
                return "An additional behavior of the SCM can select or merge another commit" + REMEDY;
            case SCM_TYPE:
                return "The job does not read its Jenkinsfile with the Git plugin" + REMEDY;
            case JOB_TYPE:
                return "Varroa cannot prove the origin of a build of this type of job.";
            default:
                return "Varroa could not read the source of the job.";
        }
    }
}
