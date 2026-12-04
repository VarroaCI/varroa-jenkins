import type { ControllerClass, ControllerClassSpec } from "../types";
import { plural } from "./plural";

/** ClassSetting is one field that a controller class sets. */
export interface ClassSetting {
  field: string;
  value: string;
  /** True when step 3 of the wizard sends the same value, and the spec wins over the class. */
  replacedByWizard: boolean;
}

function hasKeys(obj: object | undefined): obj is object {
  return obj !== undefined && Object.keys(obj).length > 0;
}

function kvList(obj: Record<string, string>): string {
  return Object.entries(obj)
    .map(([k, v]) => `${k}=${v}`)
    .join(", ");
}

/** classSettings lists each field that a class sets, in the order of the wizard summary. */
export function classSettings(spec: ControllerClassSpec): ClassSetting[] {
  const out: ClassSetting[] = [];
  const requests = spec.resources?.requests;
  const limits = spec.resources?.limits;
  const reqParts = [requests?.cpu && `cpu ${requests.cpu}`, requests?.memory && `memory ${requests.memory}`].filter(
    Boolean,
  );
  const limParts = [limits?.cpu && `cpu ${limits.cpu}`, limits?.memory && `memory ${limits.memory}`].filter(Boolean);
  const resourceText = [
    reqParts.length ? `requests ${reqParts.join(", ")}` : "",
    limParts.length ? `limits ${limParts.join(", ")}` : "",
  ]
    .filter(Boolean)
    .join(" · ");
  if (resourceText) out.push({ field: "Resources", value: resourceText, replacedByWizard: true });

  const storageText = [spec.persistence?.size, spec.persistence?.storageClass && `class ${spec.persistence.storageClass}`]
    .filter(Boolean)
    .join(" · ");
  if (storageText) out.push({ field: "Storage", value: storageText, replacedByWizard: true });

  if (hasKeys(spec.nodeSelector)) out.push({ field: "Node selector", value: kvList(spec.nodeSelector), replacedByWizard: false });
  if (spec.tolerations?.length) {
    out.push({
      field: "Tolerations",
      value: plural(spec.tolerations.length, "toleration", "tolerations"),
      replacedByWizard: false,
    });
  }
  if (hasKeys(spec.affinity)) out.push({ field: "Affinity", value: "set", replacedByWizard: false });
  if (hasKeys(spec.securityContext)) out.push({ field: "Security context", value: "set", replacedByWizard: false });
  if (hasKeys(spec.podLabels)) out.push({ field: "Pod labels", value: kvList(spec.podLabels), replacedByWizard: false });
  if (hasKeys(spec.podAnnotations)) {
    out.push({
      field: "Pod annotations",
      value: plural(Object.keys(spec.podAnnotations).length, "annotation", "annotations"),
      replacedByWizard: false,
    });
  }
  if (spec.ingressClassName) out.push({ field: "Ingress class", value: spec.ingressClassName, replacedByWizard: false });
  if (hasKeys(spec.ingressAnnotations)) {
    out.push({
      field: "Ingress annotations",
      value: plural(Object.keys(spec.ingressAnnotations).length, "annotation", "annotations"),
      replacedByWizard: false,
    });
  }
  const probeKeys = Object.keys(spec.probes ?? {}).filter((k) => spec.probes?.[k as keyof typeof spec.probes]);
  if (probeKeys.length) out.push({ field: "Probes", value: probeKeys.join(", "), replacedByWizard: false });
  const miteText = [spec.mite?.image, spec.mite?.imagePullPolicy].filter(Boolean).join(" · ");
  if (miteText) out.push({ field: "Mite image", value: miteText, replacedByWizard: false });
  if (spec.imagePullSecrets?.length) {
    out.push({ field: "Image pull secrets", value: spec.imagePullSecrets.join(", "), replacedByWizard: false });
  }
  if (spec.jvmOpts) out.push({ field: "JVM options", value: spec.jvmOpts, replacedByWizard: false });
  return out;
}

/**
 * classOptionLabel is the text of one class option. A class with sizing shows
 * its CPU, memory, and disk. A class without sizing names up to two fields. A
 * class that sets nothing says so.
 */
export function classOptionLabel(c: ControllerClass): string {
  const name = c.metadata.name;
  const spec = c.spec;
  const sizing = [
    spec.resources?.requests?.cpu && `${spec.resources.requests.cpu} CPU`,
    spec.resources?.requests?.memory,
    spec.persistence?.size && `${spec.persistence.size} disk`,
  ].filter(Boolean);
  if (sizing.length) return `${name} · ${sizing.join(", ")}`;
  const fields = classSettings(spec);
  if (fields.length === 0) return `${name} · sets nothing`;
  const shown = fields.slice(0, 2).map((f) => f.field.toLowerCase());
  const more = fields.length - shown.length;
  return `${name} · ${shown.join(", ")}${more > 0 ? ` +${more}` : ""}`;
}
