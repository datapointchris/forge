package ci

import (
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// GrantValidateCallers gives each job of workflow that calls the generated
// workflow the permissions that workflow asks for. A called workflow gets no
// more than its calling job grants, and GitHub refuses the run at startup when
// it asks for more. A job with permissions of its own keeps them, with
// actions: write added. Every other line stays as the repo wrote it.
func GrantValidateCallers(workflow string) string {
	var doc yaml.Node
	if yaml.Unmarshal([]byte(workflow), &doc) != nil || len(doc.Content) == 0 {
		return workflow
	}
	_, jobs := mappingEntry(doc.Content[0], "jobs")
	if jobs == nil || jobs.Kind != yaml.MappingNode {
		return workflow
	}
	type insertion struct {
		afterLine int
		lines     []string
	}
	var insertions []insertion
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		job := jobs.Content[i+1]
		usesKey, uses := mappingEntry(job, "uses")
		if uses == nil || uses.Value != "./"+WorkflowPath {
			continue
		}
		indent := strings.Repeat(" ", usesKey.Column-1)
		permissionsKey, permissions := mappingEntry(job, "permissions")
		switch {
		case permissions == nil:
			insertions = append(insertions, insertion{usesKey.Line, []string{
				indent + "permissions:",
				indent + "  actions: write",
				indent + "  contents: read",
			}})
		case permissions.Kind == yaml.MappingNode && len(permissions.Content) > 0:
			if _, actions := mappingEntry(permissions, "actions"); actions == nil {
				child := strings.Repeat(" ", permissions.Content[0].Column-1)
				insertions = append(insertions, insertion{permissionsKey.Line, []string{child + "actions: write"}})
			}
		}
	}
	if len(insertions) == 0 {
		return workflow
	}
	lines := strings.Split(workflow, "\n")
	slices.SortFunc(insertions, func(a, b insertion) int { return b.afterLine - a.afterLine })
	for _, each := range insertions {
		lines = slices.Insert(lines, each.afterLine, each.lines...)
	}
	return strings.Join(lines, "\n")
}

// mappingEntry is the key and value nodes of name in mapping, or nils.
func mappingEntry(mapping *yaml.Node, name string) (key, value *yaml.Node) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == name {
			return mapping.Content[i], mapping.Content[i+1]
		}
	}
	return nil, nil
}
