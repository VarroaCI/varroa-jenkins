import { useQuery } from "@tanstack/react-query";
import { bffFetch } from "./useApi";

export interface LastBootLogEntry {
  timestamp?: string;
  level?: string;
  source?: string;
  message: string;
}

const enc = (s: string) => encodeURIComponent(s);

// useLastBootLog reads the previous Jenkins container log of a controller: the
// log of the boot that failed. The boot message is part of the query key, so a
// new failure reads the log again. Each read has its own query key, so a late
// answer for an earlier controller never writes the state of the current one.
export function useLastBootLog(cluster: string, namespace: string, name: string, boot: string, enabled: boolean) {
  return useQuery({
    queryKey: ["controller-previous-log", cluster, namespace, name, boot],
    queryFn: async () => {
      const body = await bffFetch<{ items?: LastBootLogEntry[] }>(
        `/clusters/${enc(cluster)}/controllers/${enc(namespace)}/${enc(name)}/logs?previous=true&tail=500`,
      );
      return body?.items ?? [];
    },
    enabled,
    retry: false,
  });
}
