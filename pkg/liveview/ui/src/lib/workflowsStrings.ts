import type { Strings } from "./i18n";

export interface WorkflowsText {
  runs: string;
  capabilities: string;
  templates: string;
  refresh: string;
  all: string;
  running: string;
  done: string;
  failed: string;
  noRuns: string;
  noCapabilities: string;
  selectRun: string;
  horizontalDag: string;
  verticalLinks: string;
  inspector: string;
  attempts: string;
  reworks: string;
  autoCheck: string;
  tools: string;
  checks: string;
  memoryReads: string;
  memoryWrites: string;
  output: string;
  reworkReason: string;
  error: string;
  observations: string;
  openEntity: string;
  openGraph: string;
  approvalRequired: string;
  safe: string;
  operatesOn: string;
  objectTypes: string;
  linkTypes: string;
  workflowNodes: string;
  policy: string;
}

export const WORKFLOWS_STRINGS: Strings<WorkflowsText> = {
  en: {
    runs: "Runs",
    capabilities: "Capabilities",
    templates: "Templates",
    refresh: "Refresh",
    all: "All",
    running: "Running",
    done: "Done",
    failed: "Failed",
    noRuns: "No workflow runs.",
    noCapabilities: "No projected capabilities.",
    selectRun: "Select a run.",
    horizontalDag: "Horizontal Workflow DAG",
    verticalLinks: "Vertical Graph Links",
    inspector: "Node Inspector",
    attempts: "Attempts",
    reworks: "Reworks",
    autoCheck: "Auto-check",
    tools: "Tools",
    checks: "Checks",
    memoryReads: "Memory Reads",
    memoryWrites: "Memory Writes",
    output: "Output",
    reworkReason: "Rework",
    error: "Error",
    observations: "Observations",
    openEntity: "Entity",
    openGraph: "Graph",
    approvalRequired: "Approval",
    safe: "Auto",
    operatesOn: "Operates on",
    objectTypes: "Object types",
    linkTypes: "Link types",
    workflowNodes: "DAG",
    policy: "Policy",
  },
  zh: {
    runs: "运行实例",
    capabilities: "能力模型",
    templates: "双图模板",
    refresh: "刷新",
    all: "全部",
    running: "运行中",
    done: "已完成",
    failed: "失败",
    noRuns: "暂无工作流实例。",
    noCapabilities: "暂无映射能力。",
    selectRun: "选择一个实例。",
    horizontalDag: "水平工作流 DAG",
    verticalLinks: "垂直知识图谱关联",
    inspector: "节点详情",
    attempts: "尝试次数",
    reworks: "返工次数",
    autoCheck: "自动校验",
    tools: "工具",
    checks: "校验规则",
    memoryReads: "图谱读取",
    memoryWrites: "图谱写入",
    output: "输出",
    reworkReason: "返工原因",
    error: "错误",
    observations: "执行记录",
    openEntity: "实体",
    openGraph: "图谱",
    approvalRequired: "需审批",
    safe: "免审批",
    operatesOn: "作用类型",
    objectTypes: "实体类型",
    linkTypes: "关系类型",
    workflowNodes: "工作流节点",
    policy: "策略",
  },
};
