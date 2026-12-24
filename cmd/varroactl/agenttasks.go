package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/varroaci/varroa-jenkins/pkg/client"
	"github.com/varroaci/varroa-jenkins/pkg/client/stream"
)

// The times of a wait for a run. Tests override them.
var (
	taskPollInterval = 5 * time.Second
	// taskStartTimeout bounds the wait for the run record, and also the time in
	// which no read of the run list succeeds.
	taskStartTimeout = 5 * time.Minute
	// probeTranscriptTimeout bounds the read of the transcript of an ended run.
	probeTranscriptTimeout = time.Minute
)

// probeLine is the line that the task shim writes for one check. The name and the
// result have a fixed form, so no other text of the run reaches the terminal.
var probeLine = regexp.MustCompile(`^varroa-probe: ([a-z-]+): (ok|failed)$`)

var errTranscriptEnded = errors.New("the transcript ended")

func init() {
	registerRootCommand(addAgentTasksGroup)
}

// addAgentTasksGroup registers the top-level "agent-tasks" command group.
func addAgentTasksGroup(root *cobra.Command) {
	group := &cobra.Command{
		Use:   "agent-tasks",
		Short: "Read and start the agent tasks of a tenant",
	}
	runCmd := &cobra.Command{
		Use:   "run TENANT TASK [--input KEY=VALUE] [--pull-request N] [--update] [--wait]",
		Short: "Start a run of an agent task",
		Long: "Start a run of an agent task and print the id of the start request.\n" +
			"The run appears in the list of runs some seconds later, with the same request id.\n" +
			"With --wait, the command waits until the run ends or waits for an approval, and then prints the run as show does.\n" +
			"It exits 1 when the run failed, was cancelled, or was skipped.",
		Args: cobra.ExactArgs(2),
		RunE: runAgentTaskRun,
	}
	runCmd.Flags().StringArray("input", nil, "input of the run key=value (repeatable); the value is a string")
	runCmd.Flags().Bool("wait", false, "wait for the end of the run and print the end of its transcript")
	runCmd.Flags().Int("pull-request", 0, "number of a pull request of the task; the run adds commits to it")
	runCmd.Flags().Bool("update", false, "merge the present target branch into the pull request; it needs --pull-request")
	runsCmd := &cobra.Command{
		Use:   "runs TENANT TASK",
		Short: "List the runs of an agent task, newest first",
		Args:  cobra.ExactArgs(2),
		RunE:  runAgentTaskRuns,
	}
	runsCmd.Flags().Int("limit", 50, "the maximum number of runs, from 1 to 200")
	group.AddCommand(
		&cobra.Command{
			Use:   "list TENANT",
			Short: "List the agent tasks of a tenant",
			Args:  cobra.ExactArgs(1),
			RunE:  runAgentTasksList,
		},
		&cobra.Command{
			Use:   "get TENANT TASK",
			Short: "Show one agent task; -o yaml or json shows the whole task",
			Args:  cobra.ExactArgs(2),
			RunE:  runAgentTasksGet,
		},
		runCmd,
		&cobra.Command{
			Use:   "probe TENANT TASK",
			Short: "Check the image of an agent task with a probe run",
			Long: "Start a probe run, wait until it ends, and print the result of each check.\n" +
				"The command exits 1 when a check failed or when the run did not complete.",
			Args: cobra.ExactArgs(2),
			RunE: runAgentTaskProbe,
		},
		runsCmd,
		newAgentTaskShowCommand(),
	)
	root.AddCommand(group)
}

// taskNamespace returns the --namespace flag. It does not read the default
// namespace of the context, because that one names the namespace of controllers.
func taskNamespace(cmd *cobra.Command) *string {
	if ns, _ := cmd.Flags().GetString("namespace"); ns != "" {
		return &ns
	}
	return nil
}

func runAgentTasksList(cmd *cobra.Command, args []string) error {
	c, err := apiClient(cmd)
	if err != nil {
		return err
	}
	resp, err := c.ListAgentTasksWithResponse(cmd.Context(), args[0], &client.ListAgentTasksParams{Namespace: taskNamespace(cmd)})
	if err != nil {
		return err
	}
	if resp.JSON200 == nil {
		return errFromResponse(resp.Body, resp.StatusCode())
	}
	return renderAgentTasks(cmd, resp.JSON200.Items, resp.JSON200.Items)
}

func runAgentTasksGet(cmd *cobra.Command, args []string) error {
	c, err := apiClient(cmd)
	if err != nil {
		return err
	}
	resp, err := c.GetAgentTaskWithResponse(cmd.Context(), args[0], args[1], &client.GetAgentTaskParams{Namespace: taskNamespace(cmd)})
	if err != nil {
		return err
	}
	if resp.JSON200 == nil {
		return errFromResponse(resp.Body, resp.StatusCode())
	}
	return renderAgentTasks(cmd, *resp.JSON200, []client.ComponentsSchemasAgentTask{*resp.JSON200})
}

// renderAgentTasks applies the uniform output formats. whole is the value of the
// json and yaml formats.
func renderAgentTasks(cmd *cobra.Command, whole any, items []client.ComponentsSchemasAgentTask) error {
	names := make([]string, len(items))
	rows := make([][]string, len(items))
	for i, t := range items {
		names[i] = t.Namespace + "/" + t.Name
		accepted := "yes"
		if !t.Acceptance.Accepted {
			accepted = string(t.Acceptance.Reason)
		}
		last, at, next := "-", "-", "-"
		if r := t.Status.LastRun; r != nil {
			last, at = r.State, formatAge(r.At)
		}
		if t.Status.NextFire != nil {
			next = t.Status.NextFire.UTC().Format(time.RFC3339)
		}
		rows[i] = []string{t.Namespace, t.Name, accepted, last, at, next}
	}
	return renderRows(cmd, whole, names, []string{"NAMESPACE", "NAME", "ACCEPTED", "LAST-RUN", "LAST-AGE", "NEXT-FIRE"}, rows)
}

func renderRows(cmd *cobra.Command, whole any, names, headers []string, rows [][]string) error {
	out := cmd.OutOrStdout()
	o, _ := cmd.Flags().GetString("output")
	switch o {
	case "json":
		return printJSON(out, whole)
	case "yaml":
		return printYAML(out, whole)
	case "name":
		for _, name := range names {
			_, _ = fmt.Fprintln(out, name)
		}
		return nil
	}
	noHeaders, _ := cmd.Flags().GetBool("no-headers")
	printTable(out, headers, rows, noHeaders)
	return nil
}

// startAgentTask sends the start request and returns its id.
func startAgentTask(ctx context.Context, c *client.ClientWithResponses, tenant, task string, body client.RunAgentTaskJSONRequestBody) (string, error) {
	resp, err := c.RunAgentTaskWithResponse(ctx, tenant, task, body)
	if err != nil {
		return "", err
	}
	if resp.JSON202 == nil {
		return "", errFromResponse(resp.Body, resp.StatusCode())
	}
	return resp.JSON202.RequestId, nil
}

func runAgentTaskRun(cmd *cobra.Command, args []string) error {
	flags, err := parseKeyValueFlags(cmd, "input")
	if err != nil {
		return err
	}
	var body client.RunAgentTaskJSONRequestBody
	if len(flags) > 0 {
		inputs := make(map[string]any, len(flags))
		for k, v := range flags {
			inputs[k] = v
		}
		body.Inputs = &inputs
	}
	if cmd.Flags().Changed("pull-request") {
		n, _ := cmd.Flags().GetInt("pull-request")
		if n < 1 {
			return usagef("--pull-request must be at least 1")
		}
		body.PullRequest = &n
	}
	if update, _ := cmd.Flags().GetBool("update"); update {
		if body.PullRequest == nil {
			return usagef("--update needs --pull-request")
		}
		body.Update = &update
	}
	ctx, stop := signalCtx(cmd.Context())
	defer stop()
	cmd.SetContext(ctx)
	c, err := apiClient(cmd)
	if err != nil {
		return err
	}
	id, err := startAgentTask(ctx, c, args[0], args[1], body)
	if err != nil {
		return err
	}
	if wait, _ := cmd.Flags().GetBool("wait"); !wait {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), id)
		return nil
	}
	run, err := waitForTaskRun(cmd, c, args[0], args[1], id, true)
	if err != nil {
		return err
	}
	if err := showAgentTaskRun(cmd, c, args[0], args[1], run.Id, &client.GetAgentTaskRunParams{Namespace: taskNamespace(cmd)}); err != nil {
		return fmt.Errorf("run %s is %s, but the read of its transcript failed: %w", run.Id, run.State, err)
	}
	if run.State != "completed" && run.State != "waiting_approval" {
		return fmt.Errorf("run %s ended as %s: %s", run.Id, run.State, orDash(runReason(run)))
	}
	return nil
}

func runAgentTaskRuns(cmd *cobra.Command, args []string) error {
	limit, _ := cmd.Flags().GetInt("limit")
	if limit < 1 || limit > 200 {
		return usagef("--limit must be from 1 to 200")
	}
	c, err := apiClient(cmd)
	if err != nil {
		return err
	}
	items, _, err := agentTaskRuns(cmd, c, args[0], args[1], limit)
	if err != nil {
		return err
	}
	names := make([]string, len(items))
	rows := make([][]string, len(items))
	for i, r := range items {
		names[i] = r.Id
		exit := "-"
		if r.ExitCode != nil {
			exit = strconv.Itoa(*r.ExitCode)
		}
		rows[i] = []string{r.Id, r.Trigger, string(r.State), orDash(runReason(r)), exit, formatAge(r.StartedAt)}
	}
	return renderRows(cmd, items, names, []string{"RUN", "TRIGGER", "STATE", "REASON", "EXIT", "AGE"}, rows)
}

// runReason returns the cause of a run that failed, that was skipped, or that waits.
func runReason(r client.ComponentsSchemasAgentTaskRun) string {
	return firstReason(r.ErrorCode, r.SkipReason, r.WaitReason)
}

// firstReason returns the first reason that is set.
func firstReason(reasons ...*string) string {
	for _, reason := range reasons {
		if reason != nil && *reason != "" {
			return *reason
		}
	}
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// agentTaskRuns reads the newest runs. The status is 0 when no answer came.
func agentTaskRuns(cmd *cobra.Command, c *client.ClientWithResponses, tenant, task string, limit int) ([]client.ComponentsSchemasAgentTaskRun, int, error) {
	resp, err := c.ListAgentTaskRunsWithResponse(cmd.Context(), tenant, task, &client.ListAgentTaskRunsParams{Namespace: taskNamespace(cmd), Limit: &limit})
	if err != nil {
		return nil, 0, err
	}
	if resp.JSON200 == nil {
		return nil, resp.StatusCode(), errFromResponse(resp.Body, resp.StatusCode())
	}
	return resp.JSON200.Items, http.StatusOK, nil
}

func runAgentTaskProbe(cmd *cobra.Command, args []string) error {
	ctx, stop := signalCtx(cmd.Context())
	defer stop()
	cmd.SetContext(ctx)
	c, err := apiClient(cmd)
	if err != nil {
		return err
	}
	probe := true
	id, err := startAgentTask(ctx, c, args[0], args[1], client.RunAgentTaskJSONRequestBody{Probe: &probe})
	if err != nil {
		return err
	}
	run, err := waitForTaskRun(cmd, c, args[0], args[1], id, false)
	if err != nil {
		return err
	}
	if run.State == "skipped" {
		return fmt.Errorf("run %s was skipped: %s", run.Id, orDash(runReason(run)))
	}
	checks, failed, err := printProbeChecks(cmd, run.Id)
	if err != nil {
		return fmt.Errorf("read the transcript of run %s: %w", run.Id, err)
	}
	switch {
	case run.State != "completed":
		return fmt.Errorf("run %s ended as %s: %s", run.Id, run.State, orDash(runReason(run)))
	case failed > 0:
		return fmt.Errorf("%d of %d checks failed in run %s", failed, checks, run.Id)
	case checks == 0:
		return fmt.Errorf("run %s reported no check", run.Id)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "run %s completed\n", run.Id)
	return nil
}

// waitForTaskRun polls the run list until the run of a start request ends. With
// approval, it also stops at a run that waits for an approval. The server bounds
// the time of a run, so only the wait for its record and a server that does not
// answer have a limit here.
func waitForTaskRun(cmd *cobra.Command, c *client.ClientWithResponses, tenant, task, request string, approval bool) (client.ComponentsSchemasAgentTaskRun, error) {
	var none client.ComponentsSchemasAgentTaskRun
	ctx := cmd.Context()
	seen := false
	lastProgress := time.Now()
	for {
		// The list starts with the newest run, so the largest page holds the run
		// also when other triggers start runs after it.
		items, status, err := agentTaskRuns(cmd, c, tenant, task, 200)
		if ctx.Err() == nil && err != nil && status >= 400 && status < 500 {
			return none, err
		}
		for _, r := range items {
			if r.RequestId == nil || *r.RequestId != request {
				continue
			}
			if r.State != "running" && (approval || r.State != "waiting_approval") {
				return r, nil
			}
			if !seen {
				seen = true
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "run %s is running\n", r.Id)
			}
			lastProgress = time.Now()
		}
		if time.Since(lastProgress) > taskStartTimeout {
			if err != nil {
				return none, fmt.Errorf("read the runs: %w", err)
			}
			return none, fmt.Errorf("the start request %s has no run after %s; the run can still start", request, taskStartTimeout)
		}
		select {
		case <-ctx.Done():
			return none, fmt.Errorf("stopped the wait for the start request %s; its run continues", request)
		case <-time.After(taskPollInterval):
		}
	}
}

// printProbeChecks prints one line for each check in the transcript of a run. The
// first line of a name wins, because the shim writes its lines before the command
// starts.
func printProbeChecks(cmd *cobra.Command, runID string) (checks, failed int, err error) {
	cfg, err := streamConfigFromCmd(cmd, "/assistant/sessions/"+runID+"/events")
	if err != nil {
		return 0, 0, err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), probeTranscriptTimeout)
	defer cancel()
	seen := map[string]bool{}
	err = stream.Stream(ctx, cfg, func(e stream.Event) error {
		switch e.Name {
		case "done":
			return errTranscriptEnded
		case "output":
			var chunk struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(e.Data, &chunk); err != nil {
				return fmt.Errorf("read an output event: %w", err)
			}
			failed += printChecks(cmd.OutOrStdout(), chunk.Text, seen)
		}
		return nil
	})
	switch {
	case errors.Is(err, errTranscriptEnded):
		return len(seen), failed, nil
	case err == nil:
		return 0, 0, errors.New("the transcript has no end")
	}
	return 0, 0, err
}

// printChecks prints the new checks in text and returns the number that failed.
func printChecks(out io.Writer, text string, seen map[string]bool) int {
	failed := 0
	for line := range strings.Lines(text) {
		m := probeLine.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		if m == nil || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		if m[2] == "failed" {
			failed++
		}
		_, _ = fmt.Fprintf(out, "%s: %s\n", m[1], m[2])
	}
	return failed
}
