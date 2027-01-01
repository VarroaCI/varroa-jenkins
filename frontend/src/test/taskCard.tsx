import { vi } from "vitest";
import { createRef } from "react";
import { render } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { PipelineCard, type PipelineCardHandle } from "../pages/pipelines/PipelineCard";
import { StageFrame } from "../pages/pipelines/StageFrame";
import type { TaskApproval } from "../pages/pipelines/useTaskApprovals";
import type { RunAgentTask, RunStage } from "../types";

const T0 = Date.parse("2026-01-01T00:00:00Z");
const NO_FRAMES: never[] = [];

/** taskStage is a passed stage. A higher id starts later. */
export const taskStage = (stageId: string, name: string, over: Partial<RunStage> = {}): RunStage => ({
  stageId,
  name,
  status: "SUCCESS",
  startedAt: new Date(T0 + Number(stageId) * 1000).toISOString(),
  durationMs: 1000,
  ...over,
});

/** renderTaskCard renders the card Pipeline of a build with task runs. The caller stubs the width of the frame. */
export function renderTaskCard(
  stages: RunStage[],
  agentTasks: RunAgentTask[] | undefined,
  { current = null, approvals = [], terminal = true }: { current?: string | null; approvals?: TaskApproval[]; terminal?: boolean } = {},
) {
  const onSelect = vi.fn();
  const card = createRef<PipelineCardHandle>();
  let props = { stages, agentTasks, current, terminal };
  const tree = () => (
    <MemoryRouter>
      <StageFrame frames={NO_FRAMES} version={0} {...props}>
        <PipelineCard ref={card} onSelect={onSelect} skipTo="after" approvals={approvals} />
        <p id="after" tabIndex={-1}>after the card</p>
      </StageFrame>
    </MemoryRouter>
  );
  const view = render(tree());
  return {
    onSelect,
    card,
    update: (next: Partial<typeof props>) => {
      props = { ...props, ...next };
      view.rerender(tree());
    },
  };
}
