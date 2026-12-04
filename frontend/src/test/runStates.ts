import { RUN_RESULTS } from "../components/runs/runGlyph";

/** RunStateSample is one run state that a run surface must render. */
export interface RunStateSample {
  name: string;
  status: string;
  result?: string;
  pendingInput?: boolean;
}

/** RUN_STATE_SAMPLES holds one run of each state. A surface test renders each one. */
export const RUN_STATE_SAMPLES: RunStateSample[] = [
  ...RUN_RESULTS.map((result) => ({ name: result, status: "COMPLETED", result })),
  { name: "DUPLICATE", status: "DUPLICATE", result: "ABORTED" },
  { name: "RUNNING", status: "RUNNING" },
  { name: "QUEUED", status: "QUEUED" },
  { name: "WAITING", status: "RUNNING", pendingInput: true },
];
