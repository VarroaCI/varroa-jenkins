// FeaturesProvider reads which opt-in features the install has on. Each row,
// route, card, tab, and control of a feature asks useFeatures, so no other
// place decides.
import { createContext, useContext, useMemo, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { getFeatures } from "../api/client";
import type { Features } from "../types";

/**
 * FEATURES_OFF is the answer while the first read is pending and when it fails. Its
 * keys are the features that the provider gives, so each field of Features is
 * required: a field with no entry here is a type error.
 */
export const FEATURES_OFF: Features = { agentTasks: false, secretsEngine: false };

/** featuresOf gives each feature of FEATURES_OFF from the answer. Only true turns a feature on. */
function featuresOf(answer: Partial<Features> | undefined): Features {
  const features = { ...FEATURES_OFF };
  for (const name of Object.keys(FEATURES_OFF) as (keyof Features)[]) {
    features[name] = answer?.[name] === true;
  }
  return features;
}

const FeaturesCtx = createContext<Features>(FEATURES_OFF);
const FeaturesPendingCtx = createContext(false);

/** useFeatures answers which opt-in features are on. Outside a provider each one is off. */
export function useFeatures(): Features {
  return useContext(FeaturesCtx);
}

/** useFeaturesPending answers true until the read answers or fails. Only a route needs it, to show no not-found page too early. */
export function useFeaturesPending(): boolean {
  return useContext(FeaturesPendingCtx);
}

/**
 * FeaturesProvider reads GET /features when it mounts and the query cache holds no
 * answer. The answer does not go stale by time. An invalidation of the full query
 * cache reads again. It needs a signed-in caller above it.
 */
export function FeaturesProvider({ children }: { children: ReactNode }) {
  const { data, isPending } = useQuery({
    queryKey: ["features"],
    queryFn: getFeatures,
    staleTime: Infinity,
    // A failed read shows no notice. A failed first read leaves each feature off. A
    // failed later read keeps the last answer, so a short fault removes no open route.
    throwOnError: false,
  });
  const features = useMemo(() => featuresOf(data), [data]);
  return (
    <FeaturesCtx.Provider value={features}>
      <FeaturesPendingCtx.Provider value={isPending}>{children}</FeaturesPendingCtx.Provider>
    </FeaturesCtx.Provider>
  );
}
