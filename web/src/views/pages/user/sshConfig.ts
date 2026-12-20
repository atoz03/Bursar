import type { UserLiveNode } from "../../../lib/api";

// Builds ~/.ssh/config Host blocks for the user's bound node accounts. Every node is reached through
// the platform's shared SSH host (ssh_host) on its own port (ssh_port: the node ID for numeric IDs,
// otherwise 22), so each block names both. The Host alias is the node ID; a node with several
// accounts gets <node>-<account>.

export type SSHConfigEntry = {
  key: string;
  nodeId: string;
  user: string;
  alias: string;
  host: string;
  port: number;
};

export type SSHConfigOptions = {
  identityFile: string;
  includeKeepAlive: boolean;
  platformName?: string;
  generatedAt?: Date;
};

const SAFE_TOKEN = /^[A-Za-z0-9._@:\-\[\]]+$/;

function clean(value: unknown): string {
  return String(value ?? "")
    .replace(/[\r\n]+/g, " ")
    .trim();
}

function sshPort(value: unknown): number {
  const port = Number(value);
  return Number.isInteger(port) && port > 0 && port <= 65535 ? port : 22;
}

export function sshConfigEntries(nodes: readonly UserLiveNode[]): SSHConfigEntry[] {
  const out: SSHConfigEntry[] = [];
  for (const node of nodes) {
    const nodeId = clean(node.node_id);
    const host = clean(node.ssh_host);
    if (!nodeId || !host) continue;
    const users = (node.local_usernames?.length ? node.local_usernames : [node.local_username]).map(clean).filter(Boolean);
    const port = sshPort(node.ssh_port);
    users.forEach((user) => {
      out.push({
        key: `${nodeId}/${user}`,
        nodeId,
        user,
        alias: users.length > 1 ? `${nodeId}-${user}` : nodeId,
        host,
        port,
      });
    });
  }
  return out.sort((a, b) => a.nodeId.localeCompare(b.nodeId, undefined, { numeric: true }) || a.user.localeCompare(b.user));
}

// The identity path is written as given; a path with spaces is quoted, as ssh_config allows.
function identityValue(path: string): string {
  const v = clean(path);
  if (!v) return "";
  return /\s/.test(v) ? `"${v.replace(/"/g, "")}"` : v;
}

function pad(n: number): string {
  return String(n).padStart(2, "0");
}

export function buildSSHConfig(entries: readonly SSHConfigEntry[], options: SSHConfigOptions): string {
  const lines: string[] = [];
  const at = options.generatedAt;
  if (at) {
    const stamp = `${at.getFullYear()}-${pad(at.getMonth() + 1)}-${pad(at.getDate())} ${pad(at.getHours())}:${pad(at.getMinutes())}`;
    const name = clean(options.platformName);
    lines.push(`# ${name ? `${name} nodes` : "Nodes"}, generated ${stamp}`);
  }
  const identity = identityValue(options.identityFile);
  for (const entry of entries) {
    if (!SAFE_TOKEN.test(entry.host) || !SAFE_TOKEN.test(entry.user) || !SAFE_TOKEN.test(entry.alias)) continue;
    if (lines.length) lines.push("");
    lines.push(`Host ${entry.alias}`);
    lines.push(`    HostName ${entry.host}`);
    lines.push(`    Port ${entry.port}`);
    lines.push(`    User ${entry.user}`);
    if (identity) {
      lines.push(`    IdentityFile ${identity}`);
      lines.push("    IdentitiesOnly yes");
    }
    if (options.includeKeepAlive) lines.push("    ServerAliveInterval 60");
  }
  return lines.join("\n") + "\n";
}
