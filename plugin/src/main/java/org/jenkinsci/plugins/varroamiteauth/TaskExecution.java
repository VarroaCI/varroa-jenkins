package org.jenkinsci.plugins.varroamiteauth;

/**
 * An execution of the agent task step. {@link VarroaTaskWaitWork} compares the ids of the live
 * executions of a build with the wait entries of its build record.
 */
interface TaskExecution {

    /** The step id of this execution, which its wait entry holds. */
    String taskStepId();
}
