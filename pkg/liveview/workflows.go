package liveview

import (
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

// WorkflowTools are the read-only workflow, capability, and starter-template
// tools the /workflows Dual-Graph page may invoke through Source.Call.
var WorkflowTools = []string{
	"workflow_list",
	"workflow_get",
	"workflow_definition_get",
	"workflow_observations",
	"workflow_tools_list",
	"capability_discover",
	"dual_graph_template_list",
}

// WorkflowOverview is the JSON payload returned by GET /api/workflows.
type WorkflowOverview struct {
	Instances    []cortexdb.WorkflowInstanceSummary  `json:"instances"`
	NextCursor   string                              `json:"next_cursor,omitempty"`
	Capabilities []cortexdb.CapabilityRecord         `json:"capabilities"`
	Templates    []cortexdb.DualGraphTemplateSummary `json:"templates"`
}

// WorkflowDetail is the JSON payload returned by GET /api/workflows/get?id=...
type WorkflowDetail struct {
	Instance     cortexdb.WorkflowInstance        `json:"instance"`
	Observations []cortexdb.WorkflowObservation   `json:"observations"`
	VerticalRefs map[string][]string              `json:"vertical_refs,omitempty"`
}

func (s *Server) handleWorkflows(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
	q := r.URL.Query()
	req := cortexdb.WorkflowInstancesRequest{
		Workflow: strings.TrimSpace(q.Get("workflow")),
		Status:   strings.TrimSpace(q.Get("status")),
		Cursor:   strings.TrimSpace(q.Get("cursor")),
	}
	req.Limit, _ = strconv.Atoi(q.Get("limit"))
	if req.Limit <= 0 {
		req.Limit = 50
	}

	ctx, cancel := s.exploreContext(r)
	defer cancel()

	var list cortexdb.WorkflowInstancesResponse
	if err := callInto(ctx, s.src.Call, "workflow_list", req, &list); err != nil {
		writeExplore(w, nil, err)
		return
	}

	out := WorkflowOverview{
		Instances:    list.Instances,
		NextCursor:   list.NextCursor,
		Capabilities: []cortexdb.CapabilityRecord{},
		Templates:    []cortexdb.DualGraphTemplateSummary{},
	}
	if out.Instances == nil {
		out.Instances = []cortexdb.WorkflowInstanceSummary{}
	}

	var caps cortexdb.CapabilityDiscoverResponse
	if err := callInto(ctx, s.src.Call, "capability_discover", cortexdb.CapabilityDiscoverRequest{}, &caps); err == nil && len(caps.Capabilities) > 0 {
		out.Capabilities = caps.Capabilities
	}

	var tmpls cortexdb.DualGraphTemplateListResponse
	if err := callInto(ctx, s.src.Call, "dual_graph_template_list", struct{}{}, &tmpls); err == nil && len(tmpls.Templates) > 0 {
		out.Templates = tmpls.Templates
	}

	writeExplore(w, out, nil)
}

func (s *Server) handleWorkflowGet(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeBadRequest(w, errors.New("missing id"))
		return
	}

	ctx, cancel := s.exploreContext(r)
	defer cancel()

	var inst cortexdb.WorkflowInstance
	if err := callInto(ctx, s.src.Call, "workflow_get", cortexdb.WorkflowGetRequest{InstanceID: id}, &inst); err != nil {
		writeExplore(w, nil, err)
		return
	}

	var obs cortexdb.WorkflowObservationsResponse
	_ = callInto(ctx, s.src.Call, "workflow_observations", cortexdb.WorkflowObservationsRequest{
		InstanceID: id,
		Limit:      500,
	}, &obs)
	if obs.Observations == nil {
		obs.Observations = []cortexdb.WorkflowObservation{}
	}

	detail := WorkflowDetail{
		Instance:     inst,
		Observations: obs.Observations,
		VerticalRefs: extractWorkflowVerticalRefs(inst, obs.Observations),
	}
	writeExplore(w, detail, nil)
}

// extractWorkflowVerticalRefs finds vertical knowledge graph node IDs touched
// by each horizontal workflow node (through expand reads, memory writes,
// registered capabilities, or IDs in resolved inputs/outputs) so the UI can
// link directly between the horizontal and vertical graphs.
func extractWorkflowVerticalRefs(inst cortexdb.WorkflowInstance, observations []cortexdb.WorkflowObservation) map[string][]string {
	refs := map[string]map[string]struct{}{}
	add := func(nodeID, verticalID string) {
		verticalID = strings.TrimSpace(verticalID)
		if nodeID == "" || verticalID == "" {
			return
		}
		if refs[nodeID] == nil {
			refs[nodeID] = map[string]struct{}{}
		}
		refs[nodeID][verticalID] = struct{}{}
	}

	// Collect capability nodes for tools declared on each workflow node.
	for _, n := range inst.Nodes {
		for _, toolRef := range n.Tools {
			name, _, _ := strings.Cut(strings.TrimSpace(toolRef), "@")
			if name != "" {
				add(n.ID, cortexdb.CapabilityIDPrefix+name)
			}
		}
		collectVerticalIDsFromValue(n.Output, func(id string) { add(n.ID, id) })
	}

	// Collect vertical graph references from observations (memory_read, memory_write, input_resolved).
	for _, o := range observations {
		if o.NodeID == "" || len(o.Data) == 0 {
			continue
		}
		collectVerticalIDsFromValue(o.Data, func(id string) { add(o.NodeID, id) })
		if memID, ok := o.Data["memory_id"].(string); ok && strings.TrimSpace(memID) != "" {
			if strings.HasPrefix(memID, "memory:") {
				add(o.NodeID, memID)
			} else {
				add(o.NodeID, "memory:"+memID)
			}
		}
	}

	if len(refs) == 0 {
		return nil
	}
	out := make(map[string][]string, len(refs))
	for nodeID, set := range refs {
		list := make([]string, 0, len(set))
		for id := range set {
			list = append(list, id)
		}
		sort.Strings(list)
		out[nodeID] = list
	}
	return out
}

var verticalNodePrefixes = []string{
	"entity:", "memory:", "document:", "chunk:", "capability:", "object_type:",
	"svc:", "db:", "env:", "lib:", "incident:", "deployment:", "runbook:",
}

func looksLikeVerticalNodeID(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 160 || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	for _, p := range verticalNodePrefixes {
		if strings.HasPrefix(s, p) && len(s) > len(p) {
			return true
		}
	}
	return false
}

func collectVerticalIDsFromValue(v any, emit func(string)) {
	switch x := v.(type) {
	case string:
		if looksLikeVerticalNodeID(x) {
			emit(x)
		}
	case []any:
		for _, item := range x {
			collectVerticalIDsFromValue(item, emit)
		}
	case []string:
		for _, item := range x {
			if looksLikeVerticalNodeID(item) {
				emit(item)
			}
		}
	case map[string]any:
		if id, ok := x["node_id"].(string); ok && looksLikeVerticalNodeID(id) {
			emit(id)
		}
		if id, ok := x["resolved_entity_id"].(string); ok && id != "" {
			emit(id)
		}
		for k, val := range x {
			if k == "id" {
				if id, ok := val.(string); ok && looksLikeVerticalNodeID(id) {
					emit(id)
				}
				continue
			}
			collectVerticalIDsFromValue(val, emit)
		}
	}
}
