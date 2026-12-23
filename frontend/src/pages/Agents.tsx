// Agents lists every TenantAgent of the brood: its Tenant, its cluster, its state,
// its sessions and spend today, and its unattended grant. The unattended
// toggle shows to a holder of tenantagents:unattended and asks first. With
// agent tasks on, a second tab lists the agent tasks.
import { useSearchParams } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { listAgents, putAgentUnattended } from "../api/client";
import { usePermissions, canDoGlobal } from "../hooks/usePermissions";
import { useFeatures } from "../context/FeaturesContext";
import { Card } from "../components/Card";
import { Tabs, tabPanelProps } from "../components/Tabs";
import type { TenantAgentItem } from "../types/tenantAgent";
import { AgentsTasksTab } from "./AgentsTasksTab";
import styles from "./Agents.module.css";

const TABS = [
  { id: "agents", label: "Tenant agents" },
  { id: "tasks", label: "Tasks" },
];

/** Agents renders the Tenant agents of every cluster. With agent tasks on, it also holds the Tasks tab. */
export default function Agents() {
  const tasksOn = useFeatures().agentTasks;
  const [params, setParams] = useSearchParams();
  const activeTab = tasksOn && params.get("tab") === "tasks" ? "tasks" : "agents";
  return (
    <div className={styles.page}>
      <h1 className={styles.title}>Tenant agents</h1>
      {tasksOn ? (
        <>
          <Tabs
            tabs={TABS}
            activeTab={activeTab}
            idBase="agents"
            ariaLabel="Tenant agents and tasks"
            onSelect={(id) => setParams({ tab: id })}
          />
          <div {...tabPanelProps("agents", activeTab)}>
            {activeTab === "tasks" ? <AgentsTasksTab /> : <TenantAgentsList />}
          </div>
        </>
      ) : <TenantAgentsList />}
    </div>
  );
}

/** TenantAgentsList lists the Tenant agents with the unattended toggle. */
function TenantAgentsList() {
  const queryClient = useQueryClient();
  const perms = usePermissions().data;
  const canToggle = canDoGlobal(perms, "tenantagents", "unattended");
  const list = useQuery({ queryKey: ["tenant-agents-all"], queryFn: listAgents });

  const toggle = async (item: TenantAgentItem) => {
    const grant = item.unattendedGranted.length === 0;
    const verb = grant ? "Grant" : "Revoke";
    if (!window.confirm(`${verb} unattended writes for ${item.namespace}/${item.name}?`)) return;
    await putAgentUnattended(item.namespace, item.name, grant);
    void queryClient.invalidateQueries({ queryKey: ["tenant-agents-all"] });
  };

  return (
    <Card title="All Tenant agents">
      {list.isPending && <p>Loading Tenant agents…</p>}
      {list.error && <p role="alert">The Tenant agents could not be read.</p>}
      {list.data && list.data.items.length === 0 && <p>No Tenant agents are configured.</p>}
      {list.data && list.data.items.length > 0 && (
        <div className={styles.tableScroll}>
          <table className={styles.table}>
            <thead>
              <tr>
                <th scope="col">Name</th>
                <th scope="col">Tenant</th>
                <th scope="col">Cluster</th>
                <th scope="col">State</th>
                <th scope="col">Sessions today</th>
                <th scope="col">Failed today</th>
                <th scope="col">Spend today</th>
                <th scope="col">Unattended</th>
                <th scope="col">Errors</th>
              </tr>
            </thead>
            <tbody>
              {list.data.items.map((item) => (
                <tr key={`${item.namespace}/${item.name}`}>
                  <td>{item.namespace}/{item.name}</td>
                  <td>{item.tenant}</td>
                  <td>{item.cluster || "-"}</td>
                  <td>
                    {item.paused ? `Paused: ${item.paused.reason}` : item.enabled ? "Active" : "Disabled"}
                  </td>
                  <td>{item.sessionsToday}</td>
                  <td>{item.failedToday}</td>
                  <td>{item.spendToday}</td>
                  <td>
                    {item.unattendedGranted.length > 0 ? `Granted: ${item.unattendedGranted.join(", ")}` : "Not granted"}
                    {canToggle && (
                      <button type="button" onClick={() => void toggle(item)}>
                        {item.unattendedGranted.length > 0 ? "Revoke" : "Grant"}
                      </button>
                    )}
                  </td>
                  <td>
                    {item.conditions.length === 0 ? "None" : item.conditions.map((c) => c.reason).join(", ")}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </Card>
  );
}
