package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/varroaci/varroa-jenkins/pkg/client"
)

// showValueBytes bounds the inputs and the result file in the text form. The json
// and yaml formats show them whole.
const showValueBytes = 1 << 10

func newAgentTaskShowCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show TENANT TASK [RUN]",
		Short: "Show one run of an agent task and the end of its transcript",
		Long: "Show one run of an agent task: its state, its error message, its open approval, and the last lines of its transcript.\n" +
			"Without RUN, the command shows the newest run. -o yaml or json shows the whole answer.",
		Args: cobra.RangeArgs(2, 3),
		RunE: runAgentTaskShow,
	}
	cmd.Flags().Int("lines", 100, "the number of transcript lines, from 1 to 500")
	cmd.Flags().Int64("from-line", 0, "the first transcript line, counted from 1; without it, the command shows the last lines")
	return cmd
}

func runAgentTaskShow(cmd *cobra.Command, args []string) error {
	lines, _ := cmd.Flags().GetInt("lines")
	if lines < 1 || lines > 500 {
		return usagef("--lines must be from 1 to 500")
	}
	params := client.GetAgentTaskRunParams{Namespace: taskNamespace(cmd), Lines: &lines}
	if cmd.Flags().Changed("from-line") {
		from, _ := cmd.Flags().GetInt64("from-line")
		if from < 1 {
			return usagef("--from-line must be at least 1")
		}
		params.FromLine = &from
	}
	c, err := apiClient(cmd)
	if err != nil {
		return err
	}
	var run string
	if len(args) == 3 {
		run = args[2]
	} else {
		items, _, err := agentTaskRuns(cmd, c, args[0], args[1], 1)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			return fmt.Errorf("the agent task %s has no run", args[1])
		}
		run = items[0].Id
	}
	return showAgentTaskRun(cmd, c, args[0], args[1], run, &params)
}

// showAgentTaskRun reads one run and prints it in the output format.
func showAgentTaskRun(cmd *cobra.Command, c *client.ClientWithResponses, tenant, task, run string, params *client.GetAgentTaskRunParams) error {
	resp, err := c.GetAgentTaskRunWithResponse(cmd.Context(), tenant, task, run, params)
	if err != nil {
		return err
	}
	if resp.JSON200 == nil {
		return errFromResponse(resp.Body, resp.StatusCode())
	}
	out := cmd.OutOrStdout()
	o, _ := cmd.Flags().GetString("output")
	switch o {
	case "json":
		return printJSON(out, resp.JSON200)
	case "yaml":
		return printYAML(out, resp.JSON200)
	case "name":
		_, err = fmt.Fprintln(out, resp.JSON200.Id)
		return err
	}
	_, err = io.WriteString(out, plainText(agentTaskRunText(resp.JSON200)))
	return err
}

// agentTaskRunText returns the text form of one run.
func agentTaskRunText(r *client.ComponentsSchemasAgentTaskRunDetail) string {
	var b strings.Builder
	field := func(name, value string) {
		if value != "" {
			_, _ = fmt.Fprintf(&b, "%-14s %s\n", name+":", strings.Join(strings.Fields(value), " "))
		}
	}
	at := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	}
	field("Run", r.Id)
	field("State", string(r.State))
	field("Reason", firstReason(r.ErrorCode, r.SkipReason, r.WaitReason))
	if r.ErrorMessage != nil {
		field("Message", *r.ErrorMessage)
	}
	field("Trigger", r.Trigger)
	field("Started", at(&r.StartedAt))
	field("Ended", at(r.EndedAt))
	if r.ExitCode != nil {
		field("Exit code", strconv.Itoa(*r.ExitCode))
	}
	if r.Inputs != nil {
		field("Inputs", shortJSON(*r.Inputs))
	}
	if r.Result != nil {
		field("Result", shortJSON(r.Result))
	}
	if r.PullRequestUrl != nil {
		field("Pull request", *r.PullRequestUrl)
	}
	if a := r.Approval; a != nil {
		field("Approval", a.Title)
		field("Branch", a.Branch)
		commits, files := 0, 0
		if a.Commits != nil {
			commits = len(*a.Commits)
		}
		if a.Files != nil {
			files = len(*a.Files)
		}
		field("Change", fmt.Sprintf("commits %d, files %d, lines +%d -%d", commits, files, a.Insertions, a.Deletions))
		field("Expires", at(&a.ExpiresAt))
		if a.Url != nil {
			field("Decide at", *a.Url)
		}
	}
	t := r.Transcript
	switch {
	case t.TotalLines == 0:
		b.WriteString("\nThe transcript is empty.\n")
	case t.StartLine == 0:
		_, _ = fmt.Fprintf(&b, "\nThe transcript has %d lines.\n", t.TotalLines)
	default:
		_, _ = fmt.Fprintf(&b, "\nTranscript, lines %d to %d of %d:\n%s\n", t.StartLine, t.EndLine, t.TotalLines, t.Text)
	}
	return b.String()
}

// shortJSON returns the JSON of v on one line, or its size when it is too long.
func shortJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) > showValueBytes {
		return fmt.Sprintf("%d bytes; -o json shows it", len(raw))
	}
	return string(raw)
}

// plainText drops each control character except the line end and the tab. A program
// in a sandbox writes most of the text of a run, so none of it may move the cursor.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}
