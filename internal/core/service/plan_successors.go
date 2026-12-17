package service

import (
	"slices"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-models/v2/pkg/dsl"
)

// planSuccessors maps each stage of an expanded plan, by node key, to the stages that follow it on
// the forward flow (definition LLD §3.3.12.2). It reads the steps from last to first, so what
// follows a step is known when the step is read.
func planSuccessors(plan *dsl.CompiledPlan) map[string][]string {
	w := &successorWalk{departments: make(map[string]*dsl.DepartmentDef, len(plan.Departments)), next: map[string][]string{}}
	for i := range plan.Departments {
		w.departments[plan.Departments[i].ID] = &plan.Departments[i]
	}
	w.steps(plan.Execution.Steps, nil)
	for i := range plan.Departments {
		for j := range plan.Departments[i].Stages {
			for _, path := range stageBoundaryPaths(&plan.Departments[i].Stages[j]) {
				w.steps(path, nil)
			}
		}
	}
	return w.next
}

type successorWalk struct {
	departments map[string]*dsl.DepartmentDef
	next        map[string][]string
}

// steps records the successors inside a step list that is followed by after, and returns the
// stages the list starts with.
func (w *successorWalk) steps(steps []dsl.ExecutionStep, after []string) []string {
	for i := len(steps) - 1; i >= 0; i-- {
		after = w.step(&steps[i], after)
	}
	return after
}

func (w *successorWalk) step(st *dsl.ExecutionStep, after []string) []string {
	for _, path := range st.BoundarySteps() {
		w.steps(path, nil)
	}
	switch {
	case len(st.Parallel) > 0:
		var first []string
		for i := range st.Parallel {
			first = appendNew(first, w.steps(st.Parallel[i].Steps, after))
		}
		return first
	case len(st.Exclusive) > 0:
		var first []string
		for i := range st.Exclusive {
			first = appendNew(first, w.branch(&st.Exclusive[i], after))
		}
		return first
	case st.SubWorkflow != nil:
		return w.steps(st.SubWorkflow.Plan.Steps, after)
	default:
		for i := len(st.Sequential) - 1; i >= 0; i-- {
			after = w.department(st.Sequential[i], "", after)
		}
		return after
	}
}

func (w *successorWalk) branch(b *dsl.ExclusiveBranch, after []string) []string {
	if b.RevertToDept != "" {
		return nil
	}
	if b.Terminates {
		after = nil
	}
	if len(b.Steps) > 0 || b.Target == "" {
		return w.steps(b.Steps, after)
	}
	from := b.TargetNodeID
	if from == "" {
		from = b.TargetStage
	}
	return w.department(b.Target, from, after)
}

// department chains the stages of a department and returns the one it is entered at: the stage
// named from, or the first one.
func (w *successorWalk) department(id, from string, after []string) []string {
	d := w.departments[id]
	if d == nil {
		return after
	}
	entry := after
	for i := len(d.Stages) - 1; i >= 0; i-- {
		key := dsl.NodeKey(d.ID, &d.Stages[i])
		w.next[key] = appendNew(w.next[key], after)
		after = []string{key}
		if from == "" || key == d.ID+"/"+from {
			entry = after
		}
	}
	return entry
}

func stageBoundaryPaths(st *dsl.StageDef) [][]dsl.ExecutionStep {
	var paths [][]dsl.ExecutionStep
	if t := st.BoundaryTimer; t != nil {
		paths = append(paths, t.Steps)
	}
	if m := st.BoundaryMessage; m != nil {
		paths = append(paths, m.Steps)
	}
	return paths
}

func appendNew(keys, more []string) []string {
	for _, k := range more {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}
