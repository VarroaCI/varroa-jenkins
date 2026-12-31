// TenantAgentCard shows the Tenant agent of a pipelines Tenant on its home page:
// whether it is enabled, its last session, its pending approvals, and its
// spend today. The card renders nothing when the Tenant has no Tenant agent.
import { useQuery } from "@tanstack/react-query";
import { getTenantAgent } from "../../api/client";
import { labelFor } from "../../components/assistant/labels";
import { ApiError } from "../../hooks/useApi";
import { Card } from "../../components/Card";
import { Link } from "react-router-dom";
import styles from "./TenantAgentCard.module.css";

/**
 * useTenantAgent reads the accepted Tenant agent of tenant. The card and the link
 * share one request. The result is undefined with no agent, or with no read right.
 */
function useTenantAgent(tenant: string) {
  const agent = useQuery({
    queryKey: ["tenant-agent", tenant],
    queryFn: () => getTenantAgent(tenant),
    retry: (count, err) => !(err instanceof ApiError && err.status === 404) && count < 2,
  });
  if (agent.error instanceof ApiError && agent.error.status === 404) return undefined;
  return agent.data;
}

const agentHref = (tenant: string) => `/pipelines/${encodeURIComponent(tenant)}/agent`;

/** TenantAgentLink opens the Tenant agent page. It shows under the rules of the card. */
export function TenantAgentLink({ tenant, className }: { tenant: string; className?: string }) {
  if (!useTenantAgent(tenant)) return null;
  return <Link className={className} to={agentHref(tenant)}>Tenant agent</Link>;
}

/** TenantAgentCard renders the Tenant agent summary of one tenant. */
export default function TenantAgentCard({ tenant }: { tenant: string }) {
  const ta = useTenantAgent(tenant);
  if (!ta) return null;
  const last = ta.status.lastSession;
  return (
    <Card
      title="Tenant agent"
      headerRight={<Link to={agentHref(tenant)}>Open</Link>}
    >
      <dl className={styles.facts}>
        <dt>Enabled</dt>
        <dd>{ta.spec.enabled === false ? "No" : "Yes"}</dd>
        <dt>Last session</dt>
        <dd>{last ? `${labelFor("sessionStates", last.state)} · ${new Date(last.at).toLocaleString()}` : "None yet"}</dd>
        <dt>Pending approvals</dt>
        <dd>{ta.pendingApprovals}</dd>
        <dt>Spend today</dt>
        <dd>{ta.spendToday} tokens</dd>
      </dl>
    </Card>
  );
}
