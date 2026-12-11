import { getJSON, type Params } from "./client";

export interface WorkflowInstanceSummary {
  id: string;
  definition_id: string;
  definition_version: number;
  policy: string;
  status: string;
  revision: number;
  run_id?: string;
  created_at: string;
  updated_at: string;
}

export interface WorkflowGraphCheck {
  kind: string;
  args?: Record<string, unknown>;
  allow_absent?: boolean;
  max_uncited?: number;
}

export interface WorkflowMemoryOp {
  op: string;
  as?: string;
  args?: Record<string, unknown>;
}

export interface WorkflowMemory {
  reads?: WorkflowMemoryOp[];
  writes?: WorkflowMemoryOp[];
}

export interface WorkflowNodeState {
  id: string;
  kind: "reasoning" | "execution" | "decision" | "validation" | (string & {});
  name?: string;
  after?: string[];
  tools?: string[];
  branches?: Record<string, string[]>;
  validates?: string[];
  redo_from?: string;
  checks?: WorkflowGraphCheck[];
  auto_validate?: boolean;
  memory?: WorkflowMemory;
  state: "pending" | "ready" | "running" | "done" | "failed" | "skipped" | "cancelled" | (string & {});
  attempts: number;
  waiting?: string;
  output?: Record<string, unknown>;
  error?: string;
  branch?: string;
  passed?: boolean;
  worker?: string;
  started_at?: string;
  ended_at?: string;
  reworks?: number;
  rework?: Record<string, unknown>;
}

export interface WorkflowPolicy {
  name: string;
  version?: number;
  mode: string;
  on_failure?: string;
  on_validation_fail?: string;
  max_rework?: number;
}

export interface WorkflowInstance {
  id: string;
  definition_id: string;
  definition_version: number;
  policy: WorkflowPolicy;
  status: string;
  revision: number;
  input?: Record<string, unknown>;
  error?: string;
  nodes: WorkflowNodeState[];
  run_id?: string;
  created_at: string;
  updated_at: string;
}

export interface WorkflowObservation {
  seq: number;
  instance_id: string;
  at: string;
  kind: string;
  node_id?: string;
  attempt?: number;
  data?: Record<string, unknown>;
}

export interface CapabilityRecord {
  node_id: string;
  name: string;
  version: number;
  kind: string;
  effect: string;
  description?: string;
  operates_on?: string[];
  requires_approval: boolean;
}

export interface DualGraphTemplateSummary {
  name: string;
  title: string;
  description: string;
  ontology_schema: string;
  object_types: string[];
  link_types: string[];
  workflow_id: string;
  policy_name: string;
  tools: string[];
  workflow_node_ids: string[];
}

export interface WorkflowOverview {
  instances: WorkflowInstanceSummary[];
  next_cursor?: string;
  capabilities: CapabilityRecord[];
  templates: DualGraphTemplateSummary[];
}

export interface WorkflowDetail {
  instance: WorkflowInstance;
  observations: WorkflowObservation[];
  vertical_refs?: Record<string, string[]>;
}

export const workflowsApi = {
  overview: (params?: { status?: string; workflow?: string; limit?: number }, signal?: AbortSignal) =>
    getJSON<WorkflowOverview>("api/workflows", params as Params | undefined, signal),
  get: (id: string, signal?: AbortSignal) =>
    getJSON<WorkflowDetail>("api/workflows/get", { id }, signal),
};
