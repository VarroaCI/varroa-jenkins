import { useMemo, useState } from "react";
import { useMutation } from "@tanstack/react-query";
import type { RJSFSchema } from "@rjsf/utils";
import { customizeValidator } from "@rjsf/validator-ajv8";
import { VarroaForm } from "../../components/specform/VarroaFormTheme";
import { createRun } from "../../api/client";
import { uuidv7 } from "../../lib/uuidv7";
import type { PipelineParameter, PipelineParameterKind } from "../../types";
import styles from "./RunDrawer.module.css";

const validator = customizeValidator();

// The parameter kinds of the conversion table. A kind outside this set
// renders as a plain string field, because the table promises no schema for it.
const KNOWN_KINDS = new Set<PipelineParameterKind>(["string", "boolean", "choice", "text", "password"]);

const PASSWORD_HELP = "The run record does not keep this value. An empty field uses the default of the job.";
const FILE_HELP = "A file parameter cannot be set from this page. The build starts without a file.";

function choicesOf(param: PipelineParameter): unknown[] {
  return Array.isArray(param.schema?.enum) ? param.schema.enum : [];
}

/** Converts one parameter into a JSON Schema property, per the conversion
 * table: string to string, boolean to boolean, choice to string with an
 * enumeration, text and password to string (the widget carries the rest). A
 * parameter type the table does not know renders as a plain string field,
 * always named by its own title. */
function paramProperty(param: PipelineParameter): Record<string, unknown> {
  const known = KNOWN_KINDS.has(param.kind) && param.schema && Object.keys(param.schema).length > 0;
  const base = known ? param.schema : { type: "string" };
  return { ...base, title: param.name };
}

function paramUiSchema(param: PipelineParameter): Record<string, unknown> {
  const ui: Record<string, unknown> = {};
  // The form theme shows no description for a checkbox, so a boolean shows it
  // as its help text.
  if (param.description) ui[param.kind === "boolean" ? "ui:help" : "ui:description"] = param.description;
  switch (param.kind) {
    case "text":
      ui["ui:widget"] = "textarea";
      break;
    case "password":
      ui["ui:widget"] = "password";
      ui["ui:help"] = PASSWORD_HELP;
      break;
    case "choice":
      ui["ui:options"] = { allowEmpty: false };
      break;
    case "file":
      ui["ui:readonly"] = true;
      ui["ui:placeholder"] = "No file";
      ui["ui:help"] = FILE_HELP;
      break;
  }
  return ui;
}

/** The value a field shows before an edit: the default that the job declares.
 * A choice with no usable default shows its first value, as Jenkins does. */
function seedValue(param: PipelineParameter): string | boolean | undefined {
  if (param.kind === "boolean") return param.defaultValue === "true";
  if (param.kind === "password" || param.kind === "file") return undefined;
  if (param.kind === "choice") {
    const choices = choicesOf(param);
    if (choices.length > 0 && !choices.includes(param.defaultValue)) return String(choices[0]);
  }
  return param.defaultValue;
}

const asText = (value: unknown): string => (value === undefined || value === null ? "" : String(value));

export interface RunDrawerProps {
  tenant: string;
  jobPath: string;
  parameters: PipelineParameter[];
  onClose: () => void;
  /** Called with the new run's id once the trigger request is accepted. */
  onSubmitted: (runId: string) => void;
}

export function RunDrawer({ tenant, jobPath, parameters, onClose, onSubmitted }: RunDrawerProps) {
  // The edits live in this state alone, so a password is gone when the
  // drawer closes. Do not move them to a store, a URL, or a query cache.
  const [edits, setEdits] = useState<Record<string, unknown>>({});
  // One client token per drawer instance (design D3a): minted once on
  // mount, and reused on every submit from this drawer, so a repeated
  // submit — deliberate or a double click — carries the same token and the
  // BFF answers with one run.
  const [clientToken] = useState(() => uuidv7());

  const schema: RJSFSchema = useMemo(() => {
    const properties: Record<string, unknown> = {};
    for (const p of parameters) properties[p.name] = paramProperty(p);
    return { type: "object", properties } as RJSFSchema;
  }, [parameters]);

  const uiSchema = useMemo(() => {
    const ui: Record<string, unknown> = {};
    for (const p of parameters) ui[p.name] = paramUiSchema(p);
    return ui;
  }, [parameters]);

  const seeds = useMemo(() => {
    const values: Record<string, unknown> = {};
    for (const p of parameters) {
      const value = seedValue(p);
      if (value !== undefined) values[p.name] = value;
    }
    return values;
  }, [parameters]);
  const formData = useMemo(() => ({ ...seeds, ...edits }), [seeds, edits]);

  const mutation = useMutation({
    mutationFn: () => {
      // The request carries the changed values alone. Jenkins applies the
      // default of each omitted parameter, and the default of a password
      // never reaches this page, so an untouched field must not go back.
      const changed: Record<string, string> = {};
      for (const p of parameters) {
        const value = asText(formData[p.name]);
        if (value !== asText(seeds[p.name])) changed[p.name] = value;
      }
      return createRun(tenant, jobPath, { clientToken, parameters: changed });
    },
    onSuccess: (res) => onSubmitted(res.runId),
  });

  return (
    <div className={styles.overlay} onClick={onClose}>
      <div
        className={styles.drawer}
        role="dialog"
        aria-modal="true"
        aria-label={`Run ${jobPath}`}
        onClick={(e) => e.stopPropagation()}
      >
        <div className={styles.head}>
          <h2 className={styles.title}>Run {jobPath}</h2>
          <button type="button" className={styles.closeBtn} onClick={onClose} aria-label="Close">
            ×
          </button>
        </div>

        <VarroaForm
          schema={schema}
          uiSchema={uiSchema}
          validator={validator}
          formData={formData}
          onChange={(e) => setEdits((e.formData ?? {}) as Record<string, unknown>)}
          onSubmit={() => mutation.mutate()}
        >
          <div className={styles.actions}>
            <button type="submit" className={styles.runBtn} disabled={mutation.isPending}>
              {mutation.isPending ? "Starting…" : "Run"}
            </button>
          </div>
        </VarroaForm>

        {mutation.isError && <p className={styles.error}>Varroa could not start this build.</p>}
      </div>
    </div>
  );
}
