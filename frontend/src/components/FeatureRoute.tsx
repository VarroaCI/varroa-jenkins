import type { ReactNode } from "react";
import { useFeatures, useFeaturesPending } from "../context/FeaturesContext";
import type { Features } from "../types";
import { NotFoundPage } from "./RecoveryState";

/**
 * FeatureRoute renders a route of an opt-in feature. With the feature off, the
 * route does not exist. While the read of the features has no answer, it shows a
 * loading state, and the page of the route does not mount.
 */
export function FeatureRoute({ feature, children }: { feature: keyof Features; children: ReactNode }) {
  const on = useFeatures()[feature];
  const pending = useFeaturesPending();
  if (on) return children;
  return pending ? <p role="status">Loading…</p> : <NotFoundPage />;
}
