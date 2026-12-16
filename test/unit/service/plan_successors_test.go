package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-models/v2/pkg/dsl"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/core/service"
)

func succTask(id string) dsl.StageDef { return dsl.StageDef{Type: "prep", NodeID: id} }

func succDept(id string, stages ...dsl.StageDef) dsl.DepartmentDef {
	return dsl.DepartmentDef{ID: id, Stages: stages}
}

func succSeq(depts ...string) dsl.ExecutionStep { return dsl.ExecutionStep{Sequential: depts} }

func succNodes(t *testing.T, plan *dsl.CompiledPlan) []service.PlanNode {
	t.Helper()
	plan.Name = "main"
	raw, err := json.Marshal(dsl.CompiledCollaboration{MainPlan: "main", SchemaVersion: dsl.CurrentSchemaVersion, Plans: []*dsl.CompiledPlan{plan}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	stored := string(raw)
	v := &domain.WorkflowVersion{ID: uuid.New(), WorkflowID: uuid.New(), TenantID: uuid.New(), Status: domain.VersionStatusPublished, CompiledPlanJSON: &stored}
	got, err := nodesService(t, v).Nodes(context.Background(), v.TenantID, v.WorkflowID, v.ID)
	if err != nil {
		t.Fatalf("Nodes: %v", err)
	}
	return got.Nodes
}

func successorsOf(nodes []service.PlanNode) map[string][]string {
	out := make(map[string][]string, len(nodes))
	for _, n := range nodes {
		out[n.Key] = n.Successors
	}
	return out
}

func TestVersionNodes_SuccessorsFollowTheForwardFlow(t *testing.T) {
	tests := map[string]struct {
		plan *dsl.CompiledPlan
		want map[string][]string
	}{
		"a sequence, within and across departments": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{succDept("A", succTask("A1"), succTask("A2")), succDept("B", succTask("B1"))},
				Execution:   dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A"), succSeq("B")}},
			},
			want: map[string][]string{"A/A1": {"A/A2"}, "A/A2": {"B/B1"}, "B/B1": nil},
		},
		"an automatic stage is a successor although it is no node": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{succDept("A", succTask("A1"),
					dsl.StageDef{Type: "connector", NodeID: "C1", ConnectorType: "storage"},
					dsl.StageDef{Type: "receive_task", NodeID: "R1", Extras: map[string]string{"message": "m"}}, succTask("A2"))},
				Execution: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A")}},
			},
			want: map[string][]string{"A/A1": {"A/C1"}, "A/A2": nil},
		},
		"a revert loop gives the forward node only": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{succDept("A", succTask("A1"), succTask("A2")), succDept("B", succTask("B1"))},
				Execution: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A"), {Exclusive: []dsl.ExclusiveBranch{
					{RevertToDept: "A", RevertToNodeID: "A1", ConditionExpression: `decision = "reject"`},
					{},
				}}, succSeq("B")}},
			},
			want: map[string][]string{"A/A1": {"A/A2"}, "A/A2": {"B/B1"}, "B/B1": nil},
		},
		"an exclusive split lists every branch, in branch order": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{succDept("A", succTask("A1")), succDept("B", succTask("B1")),
					succDept("C", succTask("C0"), succTask("C1")), succDept("D", succTask("D1"))},
				Execution: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A"), {Exclusive: []dsl.ExclusiveBranch{
					{ConditionExpression: `x = "b"`, Steps: []dsl.ExecutionStep{succSeq("B")}},
					{ConditionExpression: `x = "c"`, Target: "C", TargetNodeID: "C1"},
					{ConditionExpression: `x = "end"`, Terminates: true},
					{},
				}}, succSeq("D")}},
			},
			want: map[string][]string{"A/A1": {"B/B1", "C/C1", "D/D1"}, "B/B1": {"D/D1"}, "C/C0": {"C/C1"}, "C/C1": {"D/D1"}, "D/D1": nil},
		},
		"a branch that ends the path leads nowhere": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{succDept("A", succTask("A1")), succDept("B", succTask("B1")), succDept("D", succTask("D1"))},
				Execution: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A"), {Exclusive: []dsl.ExclusiveBranch{
					{ConditionExpression: `x = "b"`, Terminates: true, Steps: []dsl.ExecutionStep{succSeq("B")}},
					{},
				}}, succSeq("D")}},
			},
			want: map[string][]string{"A/A1": {"B/B1", "D/D1"}, "B/B1": nil, "D/D1": nil},
		},
		"a parallel split lists every branch and its branches meet at the join": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{succDept("A", succTask("A1")), succDept("B", succTask("B1")), succDept("C", succTask("C1")), succDept("D", succTask("D1"))},
				Execution: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A"), {Parallel: []dsl.ParallelBranch{
					{DeptID: "B", Steps: []dsl.ExecutionStep{succSeq("B")}},
					{DeptID: "C", Steps: []dsl.ExecutionStep{succSeq("C")}},
				}}, succSeq("D")}},
			},
			want: map[string][]string{"A/A1": {"B/B1", "C/C1"}, "B/B1": {"D/D1"}, "C/C1": {"D/D1"}, "D/D1": nil},
		},
		"a sub-workflow is entered and left like the steps around it": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{succDept("A", succTask("A1")), succDept("B", succTask("B1")), succDept("D", succTask("D1")), succDept("E", succTask("E1"))},
				Execution: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A"), {SubWorkflow: &dsl.SubWorkflowStep{
					NodeID: "Sub", Name: "Sub", Plan: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("B")}},
					TimerPaths: []dsl.TimerPath{{Duration: "PT1H", TargetDept: "E", Steps: []dsl.ExecutionStep{succSeq("E")}}},
				}}, succSeq("D")}},
			},
			want: map[string][]string{"A/A1": {"B/B1"}, "B/B1": {"D/D1"}, "D/D1": nil, "E/E1": nil},
		},
		"a boundary is no successor of its host and its path ends on its own": {
			plan: &dsl.CompiledPlan{
				Departments: []dsl.DepartmentDef{
					succDept("A", dsl.StageDef{Type: "prep", NodeID: "A1", BoundaryTimer: &dsl.BoundaryTimer{
						Duration: "PT1H", Interrupting: true, TargetDept: "B", Steps: []dsl.ExecutionStep{succSeq("B"), succSeq("C")},
					}}),
					succDept("B", succTask("B1")), succDept("C", succTask("C1")), succDept("D", succTask("D1")),
				},
				Execution: dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A"), succSeq("D")}},
			},
			want: map[string][]string{"A/A1": {"D/D1"}, "B/B1": {"C/C1"}, "C/C1": nil, "D/D1": nil},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := successorsOf(succNodes(t, tc.plan)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("successors:\n got %v\nwant %v", got, tc.want)
			}
		})
	}
}

func TestVersionNodes_ReturnTheExtrasOfTheirStage(t *testing.T) {
	tagged := succTask("A1")
	tagged.Extras = map[string]string{"tier": "participation"}
	nodes := succNodes(t, &dsl.CompiledPlan{
		Departments: []dsl.DepartmentDef{succDept("A", tagged, succTask("A2"))},
		Execution:   dsl.ExecutionPlan{Steps: []dsl.ExecutionStep{succSeq("A")}},
	})
	if len(nodes) != 2 {
		t.Fatalf("%d nodes, want 2", len(nodes))
	}
	if want := map[string]string{"tier": "participation"}; !reflect.DeepEqual(nodes[0].Extras, want) {
		t.Errorf("extras = %v, want %v", nodes[0].Extras, want)
	}
	if len(nodes[1].Extras) != 0 {
		t.Errorf("extras of an untagged node = %v, want none", nodes[1].Extras)
	}
}

const succLoopBPMN = `<?xml version="1.0" encoding="UTF-8"?>
<bpmn:definitions xmlns:bpmn="http://www.omg.org/spec/BPMN/20100524/MODEL" xmlns:zeebe="http://camunda.org/schema/zeebe/1.0"
  xmlns:bpmndi="http://www.omg.org/spec/BPMN/20100524/DI" id="Def_Loop" targetNamespace="http://bpmn.io/schema/bpmn">
  <bpmn:process id="Process_Loop" name="Loop" isExecutable="true">
    <bpmn:laneSet id="LS"><bpmn:lane id="L_ops" name="Ops">
      <bpmn:extensionElements><zeebe:properties><zeebe:property name="dept_id" value="14649f77-3140-51bf-bdc3-9066944b090f"/></zeebe:properties></bpmn:extensionElements>
      <bpmn:flowNodeRef>Start</bpmn:flowNodeRef><bpmn:flowNodeRef>Prep</bpmn:flowNodeRef><bpmn:flowNodeRef>Approve</bpmn:flowNodeRef>
      <bpmn:flowNodeRef>Decide</bpmn:flowNodeRef><bpmn:flowNodeRef>Submit</bpmn:flowNodeRef><bpmn:flowNodeRef>End</bpmn:flowNodeRef>
    </bpmn:lane></bpmn:laneSet>
    <bpmn:startEvent id="Start"/>
    <bpmn:userTask id="Prep" name="Prepare"><bpmn:extensionElements>
      <zeebe:taskDefinition type="prep"/>
      <zeebe:assignmentDefinition candidateGroups="preparator" candidateUsers="018f2d3c-0000-7000-8000-0000000000a1"/>
    </bpmn:extensionElements></bpmn:userTask>
    <bpmn:userTask id="Approve" name="Approve"><bpmn:extensionElements>
      <zeebe:taskDefinition type="approve"/>
      <zeebe:assignmentDefinition candidateGroups="approver" candidateUsers="018f2d3c-0000-7000-8000-0000000000b1"/>
      <zeebe:properties><zeebe:property name="tier" value="approve"/></zeebe:properties>
    </bpmn:extensionElements></bpmn:userTask>
    <bpmn:exclusiveGateway id="Decide" default="F_forward"/>
    <bpmn:userTask id="Submit" name="Submit"><bpmn:extensionElements>
      <zeebe:taskDefinition type="prep"/>
      <zeebe:assignmentDefinition candidateGroups="preparator" candidateUsers="018f2d3c-0000-7000-8000-0000000000a1"/>
    </bpmn:extensionElements></bpmn:userTask>
    <bpmn:endEvent id="End"/>
    <bpmn:sequenceFlow id="F1" sourceRef="Start" targetRef="Prep"/>
    <bpmn:sequenceFlow id="F2" sourceRef="Prep" targetRef="Approve"/>
    <bpmn:sequenceFlow id="F3" sourceRef="Approve" targetRef="Decide"/>
    <bpmn:sequenceFlow id="F_back" sourceRef="Decide" targetRef="Prep"><bpmn:conditionExpression>= decision = "reject"</bpmn:conditionExpression></bpmn:sequenceFlow>
    <bpmn:sequenceFlow id="F_forward" sourceRef="Decide" targetRef="Submit"/>
    <bpmn:sequenceFlow id="F5" sourceRef="Submit" targetRef="End"/>
  </bpmn:process>
  <bpmndi:BPMNDiagram id="BD"><bpmndi:BPMNPlane id="BP" bpmnElement="Process_Loop">
    <bpmndi:BPMNShape id="Sh_Start" bpmnElement="Start"/>
    <bpmndi:BPMNShape id="Sh_Prep" bpmnElement="Prep"/>
    <bpmndi:BPMNShape id="Sh_Approve" bpmnElement="Approve"/>
    <bpmndi:BPMNShape id="Sh_Decide" bpmnElement="Decide"/>
    <bpmndi:BPMNShape id="Sh_Submit" bpmnElement="Submit"/>
    <bpmndi:BPMNShape id="Sh_End" bpmnElement="End"/>
    <bpmndi:BPMNEdge id="Ed_F1" bpmnElement="F1"/>
    <bpmndi:BPMNEdge id="Ed_F2" bpmnElement="F2"/>
    <bpmndi:BPMNEdge id="Ed_F3" bpmnElement="F3"/>
    <bpmndi:BPMNEdge id="Ed_F_back" bpmnElement="F_back"/>
    <bpmndi:BPMNEdge id="Ed_F_forward" bpmnElement="F_forward"/>
    <bpmndi:BPMNEdge id="Ed_F5" bpmnElement="F5"/>
  </bpmndi:BPMNPlane></bpmndi:BPMNDiagram>
</bpmn:definitions>`

// A published approve and reject loop, compiled from its BPMN: the tier
// authored on the task and the node after the loop both reach the reader.
func TestVersionNodes_PublishedLoopCarriesTierAndForwardSuccessor(t *testing.T) {
	got := publishWithLibrary(t, succLoopBPMN, nil)
	if got.err != nil {
		var invalid *domain.ValidationFailedError
		if errors.As(got.err, &invalid) {
			t.Fatalf("publish: %+v", invalid.Errors)
		}
		t.Fatalf("publish: %v", got.err)
	}
	v := &domain.WorkflowVersion{ID: uuid.New(), WorkflowID: uuid.New(), TenantID: uuid.New(), Status: domain.VersionStatusPublished, CompiledPlanJSON: &got.stored}
	read, err := nodesService(t, v).Nodes(context.Background(), v.TenantID, v.WorkflowID, v.ID)
	if err != nil {
		t.Fatalf("Nodes: %v", err)
	}
	byID := map[string]service.PlanNode{}
	for _, n := range read.Nodes {
		byID[n.NodeID] = n
	}
	if len(byID) != 3 {
		t.Fatalf("nodes = %+v, want Prep, Approve and Submit", read.Nodes)
	}
	if tier := byID["Approve"].Extras["tier"]; tier != "approve" {
		t.Errorf("tier of Approve = %q, want approve", tier)
	}
	want := map[string][]string{"Prep": {byID["Approve"].Key}, "Approve": {byID["Submit"].Key}, "Submit": nil}
	for id, w := range want {
		if !reflect.DeepEqual(byID[id].Successors, w) {
			t.Errorf("successors of %s = %v, want %v", id, byID[id].Successors, w)
		}
	}
}
