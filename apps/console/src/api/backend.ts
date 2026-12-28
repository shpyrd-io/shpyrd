import { queryString } from "./cluster-overview";
import { json, request } from "@shpyrd/shared/api/http";
import type { Api } from "./api";
import { projectArchiveActions } from "@shpyrd/shared/api/project-archives";
import type { CostQuery, ClusterMetrics, NodeUsage, Series } from "./types";

// The paths of the server at the console door. Where the server's shape
// is not the one the screens read, it is turned into it here.

const gone = { method: "DELETE" };

// What the server answers for the metrics of the cluster: charts by node.
export type ChartAnswer = { id: string; series: { name: string; points: [number, number][] }[]; error?: string };
export type MetricsAnswer = { range: string; total: NodeUsage; nodes: NodeUsage[]; charts: ChartAnswer[] };

const tones: Series["tone"][] = ["orange", "blue", "green", "violet", "neutral"];

function seriesOf(answer: MetricsAnswer, id: string): Series[] {
  const chart = answer.charts.find((c) => c.id === id);
  if (!chart || chart.error) return [];
  return chart.series.map((s, i) => ({ name: s.name, points: s.points, tone: tones[i % tones.length] }));
}

export function toClusterMetrics(answer: MetricsAnswer): ClusterMetrics {
  return { range: answer.range, total: answer.total, nodes: answer.nodes, cpu: seriesOf(answer, "cpu"), memory: seriesOf(answer, "memory") };
}

// The console's own methods answer at the door-scoped route; the
// platform's defaults at the platform one.
const overviewPath = (path: string, query: object = {}) => `/api/cluster/overview${path}?${queryString(query)}`;
const methods = (scope: "console" | "platform") => (scope === "console" ? "/api/workspace/login-methods" : "/api/auth/connectors");

const costParams = (q: CostQuery) => new URLSearchParams(Object.entries(q).filter(([, v]) => v !== undefined && v !== "").map(([k, v]) => [k, String(v)])).toString();

export const backend: Api = {
  overview: (signal) => request(overviewPath(""), { signal }),
  overviewNodes: (query, signal) => request(overviewPath("/nodes", query), { signal }),
  overviewCharts: (query, signal) => request(overviewPath("/charts", query), { signal }),
  overviewNode: (query, signal) => request(overviewPath("/node", query), { signal }),
  overviewPods: (query, signal) => request(overviewPath("/pods", query), { signal }),
  archiveProjects: () => request("/api/cluster/project-archives"),
  measureProjectPlacement: (id, group) => request(`/api/cluster/project-archives/${encodeURIComponent(id)}/placement/measure`, { method: "POST", body: JSON.stringify({ group }) }),
  projectPlacement: (id) => request(`/api/cluster/project-archives/${encodeURIComponent(id)}/placement`),
  deleteRetainedVolume: async (id, volume) => { await request(`/api/cluster/project-archives/${encodeURIComponent(id)}/retained-volumes/${encodeURIComponent(volume)}`, { method: "DELETE" }); },
  moveProject: async (id, body) => { await request(`/api/cluster/project-archives/${encodeURIComponent(id)}/move`, json("POST", body)); },
  projectArchiveStatus: (id) => projectArchiveActions(`/api/cluster/project-archives/${encodeURIComponent(id)}`).status(),
  backupProject: (id, options) => projectArchiveActions(`/api/cluster/project-archives/${encodeURIComponent(id)}`).backup(options),
  restoreProject: (id, file) => projectArchiveActions(`/api/cluster/project-archives/${encodeURIComponent(id)}`).restore(file),
  recoverProject: (id) => projectArchiveActions(`/api/cluster/project-archives/${encodeURIComponent(id)}`).recover(),
  config: () => request("/api/config"),
  me: () => request("/api/me"),
  tokenLogin: (body) => request("/api/auth/token", json("POST", body)),
  logout: () => request("/api/auth/logout", { method: "POST" }),
  workspaces: () => request("/api/workspaces"),
  links: () => request("/api/links"),
  patchSettings: (body) => request("/api/cluster/settings", json("PATCH", body)),
  cluster: () => request("/api/cluster"),
  clusterScheduling: () => request("/api/cluster/scheduling"),
  clusterMetrics: async (range) => toClusterMetrics(await request<MetricsAnswer>(`/api/cluster/metrics?range=${encodeURIComponent(range)}`)),
  helmReleases: () => request("/api/helm/releases"),
  registry: () => request("/api/cluster/registry"),
  registryGC: () => request("/api/cluster/registry/gc", { method: "POST" }),
  objectStorage: () => request("/api/cluster/object-storage"),
  postgresServers: () => request("/api/cluster/postgres-servers"),
  postgresTenants: (server, query) => {
    const p = new URLSearchParams();
    if (query.page) p.set("page", String(query.page));
    if (query.size) p.set("size", String(query.size));
    if (query.state) p.set("state", query.state);
    if (query.q) p.set("q", query.q);
    const qs = p.toString();
    return request(`/api/cluster/postgres-servers/${encodeURIComponent(server)}/databases${qs ? `?${qs}` : ""}`);
  },
  findPostgresTenants: (q) => request(`/api/cluster/postgres-databases?q=${encodeURIComponent(q)}`),
  backups: () => request("/api/cluster/backups"),
  runBackup: () => request("/api/cluster/backups", { method: "POST" }),
  license: () => request("/api/cluster/license"),
  renewLicense: () => request("/api/cluster/license/renew", { method: "POST" }),
  billingLink: () => request("/api/cluster/license/billing", { method: "POST" }),
  costs: (q) => request(`/api/cluster/costs?${costParams(q)}`),
  createCostExport: (q) => request(`/api/cluster/costs/exports?${costParams(q)}`, { method: "POST" }),
  costExport: (id) => request(`/api/cluster/costs/exports/${encodeURIComponent(id)}`),
  costExportURL: async (id) => `/api/cluster/costs/exports/${encodeURIComponent(id)}/download`,
  costDrains: () => request("/api/cluster/cost-drains"),
  addCostDrain: (body) => request("/api/cluster/cost-drains", json("POST", body)),
  removeCostDrain: async (name) => { await request(`/api/cluster/cost-drains/${encodeURIComponent(name)}`, { method: "DELETE" }); },
  ociStatus: () => request("/api/cluster/costs/oci"),
  putOCI: (body) => request("/api/cluster/costs/oci", json("PUT", body)),
  deleteOCI: async () => { await request("/api/cluster/costs/oci", { method: "DELETE" }); },
  workspaceSettings: () => request("/api/cluster/workspace-settings"),
  putWorkspaceSettings: (body) => request("/api/cluster/workspace-settings", json("PUT", body)),
  consolePrincipals: () => request("/api/cluster/principals"),
  consoleUsers: () => request("/api/cluster/console-users"),
  addConsoleUser: (body) => request("/api/cluster/console-users", json("POST", body)),
  removeConsoleUser: async (email) => { await request(`/api/cluster/console-users/${encodeURIComponent(email)}`, { method: "DELETE" }); },
  findAccounts: (q) => request(`/api/cluster/accounts?q=${encodeURIComponent(q)}`),
  accountBlocks: () => request("/api/cluster/account-blocks"),
  blockAccount: (body) => request("/api/cluster/account-blocks", json("POST", body)),
  unblockAccount: async (id) => { await request(`/api/cluster/account-blocks/${encodeURIComponent(id)}`, { method: "DELETE" }); },
  mailStatus: () => request("/api/cluster/mail"),
  mailTest: (to) => request("/api/cluster/mail/test", json("POST", { to })),
  sizes: () => request("/api/sizes"),
  saveSizes: (catalog) => request("/api/sizes", json("PUT", catalog)),
  users: () => request("/api/users"),
  createUser: (body) => request("/api/users", json("POST", body)),
  setUserPassword: (email, password) => request(`/api/users/${encodeURIComponent(email)}/password`, json("PUT", { password })),
  removeUser: (email) => request(`/api/users/${encodeURIComponent(email)}`, gone),
  loginMethods: (scope) => request(methods(scope)),
  addLoginMethod: (scope, body) => request(methods(scope), json("POST", body)),
  removeLoginMethod: (scope, id) => request(`${methods(scope)}/${encodeURIComponent(id)}`, gone),
};
