// FeaturesProvider reads which opt-in features the install has on. Each row,
// route, card, tab, and control of a feature asks useFeatures, so no other
// place decides.
import { createContext, useContext, useMemo, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { getFeatures } from "../api/client";
import type { Features } from "../types";

/** FEATURES_OFF is the answer while the read is pending and when it fails. */
export const FEATURES_OFF: Features = { agentTasks: false };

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

/** FeaturesProvider reads GET /features one time for a session. It needs a signed-in caller above it. */
export function FeaturesProvider({ children }: { children: ReactNode }) {
  const { data, isPending } = useQuery({
    queryKey: ["features"],
    queryFn: getFeatures,
    staleTime: Infinity,
    // A failed read shows no notice. It leaves each feature off.
    throwOnError: false,
  });
  const agentTasks = data?.agentTasks === true;
  const features = useMemo<Features>(() => ({ agentTasks }), [agentTasks]);
  return (
    <FeaturesCtx.Provider value={features}>
      <FeaturesPendingCtx.Provider value={isPending}>{children}</FeaturesPendingCtx.Provider>
    </FeaturesCtx.Provider>
  );
}
