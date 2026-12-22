import type { ReactNode } from "react";
import { useFeatures } from "../context/FeaturesContext";
import type { Features } from "../types";
import { NotFoundPage } from "./RecoveryState";

/** FeatureRoute renders a route of an opt-in feature. With the feature off, the route does not exist. */
export function FeatureRoute({ feature, children }: { feature: keyof Features; children: ReactNode }) {
  return useFeatures()[feature] ? children : <NotFoundPage />;
}
