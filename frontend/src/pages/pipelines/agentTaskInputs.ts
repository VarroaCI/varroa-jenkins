// The inputs of a manual run of an agent task. The dialog of Run now makes them
// here, and it checks the limits of the run route before the send.

/** PROMPT_INPUT is the key of the request of a person. docs/agents/agent-task-images.md documents it for the image. */
export const PROMPT_INPUT = "prompt";

/** The two limits mirror agentTaskMaxInputs and agentTaskMaxInputBytes in internal/api/handlers_agenttasks_run.go. */
export const MAX_INPUTS = 16;
export const MAX_INPUT_BYTES = 4096;

/** One row of More inputs. The id is the React key, so a row keeps its focus when another row goes. */
export interface InputRow {
  id: number;
  key: string;
  value: string;
}

/**
 * runInputs makes the inputs of a start from the request and the rows. inputs is
 * absent when nothing is set, and problem names the first rule that is broken.
 * A blank request and an empty row are not set. A key loses its outer spaces.
 */
export function runInputs(request: string, rows: InputRow[]): { inputs?: Record<string, string>; problem?: string } {
  const values = new Map<string, string>();
  const hasRequest = request.trim() !== "";
  if (hasRequest) values.set(PROMPT_INPUT, request);
  for (const row of rows) {
    const key = row.key.trim();
    if (key === "" && row.value === "") continue;
    if (key === "") return { problem: "An input has a value and no key." };
    if (key === PROMPT_INPUT && hasRequest) return { problem: `The request uses the key ${PROMPT_INPUT}. Use another key.` };
    if (values.has(key)) return { problem: `Two inputs have the key ${key}. Use another key.` };
    values.set(key, row.value);
  }
  if (values.size === 0) return {};
  if (values.size > MAX_INPUTS) return { problem: `A run takes at most ${MAX_INPUTS} inputs, and the request is one of them.` };
  // fromEntries makes an own property also of the key __proto__.
  const inputs = Object.fromEntries(values);
  const bytes = new TextEncoder().encode(JSON.stringify(inputs)).length;
  if (bytes > MAX_INPUT_BYTES) return { problem: `The inputs are ${bytes} bytes as JSON. The limit is ${MAX_INPUT_BYTES} bytes.` };
  return { inputs };
}
