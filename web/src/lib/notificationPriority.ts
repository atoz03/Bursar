// How a notification priority is named and coloured, in the settings and in the message list.

export function priorityShortLabel(priority?: string): string {
  if (priority === "low") return "低";
  if (priority === "high") return "高";
  if (priority === "critical") return "紧急";
  return "普通";
}

export function priorityTagType(priority?: string): "info" | "primary" | "warning" | "danger" {
  if (priority === "low") return "info";
  if (priority === "high") return "warning";
  if (priority === "critical") return "danger";
  return "primary";
}
