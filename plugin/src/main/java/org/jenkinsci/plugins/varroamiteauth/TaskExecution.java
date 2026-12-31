package org.jenkinsci.plugins.varroamiteauth;

/**
 * An execution of the agent task step. {@link VarroaTaskWaitWork} compares the ids of the live
 * executions of a build with the wait entries of its build record.
 */
interface TaskExecution {

    /** The execution id of the wait entry: the step id of a start, or the join id of a join. */
    String taskStepId();
}
