package ci

import (
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// tokenScope is one GITHUB_TOKEN permission and the access granted to it.
type tokenScope struct {
	name, access string
}

// workflowScopes is the generated workflow's own permissions, which every job
// takes unless it declares its own.
var workflowScopes = []tokenScope{{"contents", "read"}}

// cancelJobScopes is a cancel job's whole permissions.
var cancelJobScopes = []tokenScope{{"actions", "write"}}

// gitHubTokenScopes is each GITHUB_TOKEN scope the generated workflow's jobs
// use. AlreadyPassedJob reads with each, and writes with none.
var gitHubTokenScopes = slices.Concat(cancelJobScopes, workflowScopes)

// imageBuildScopes is what the shared workflow's image build asks for beside
// workflowScopes. The build reads the layer cache the release's push wrote,
// and ghcr.io serves a private package's cache only to packages: read.
var imageBuildScopes = []tokenScope{{"packages", "read"}}

// validateScopes is each scope the generated workflow's jobs ask for, the
// shared workflow's save of the main scope's caches and its image build among
// them. GitHub checks every called job's permissions at startup, a job its
// conditions skip included. So GrantValidateCallers grants each to every
// caller.
var validateScopes = slices.Concat(gitHubTokenScopes, mainCacheSaveScopes, imageBuildScopes)

// permissionLines are scopes as the lines of a permissions block, each
// indented by indent. readOnly grants every scope read alone.
func permissionLines(scopes []tokenScope, indent string, readOnly bool) []string {
	lines := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		access := scope.access
		if readOnly {
			access = "read"
		}
		lines = append(lines, indent+scope.name+": "+access)
	}
	return lines
}

// GrantValidateCallers gives each job of workflow that calls the generated
// workflow the permissions that workflow asks for. A called workflow gets no
// more than its calling job grants, and GitHub refuses the run at startup when
// it asks for more. A job with permissions of its own keeps them, with each
// scope of validateScopes it lacks added. Every other line stays as the repo
// wrote it.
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
			insertions = append(insertions, insertion{usesKey.Line, append([]string{indent + "permissions:"}, permissionLines(validateScopes, indent+"  ", false)...)})
		case permissions.Kind == yaml.MappingNode && len(permissions.Content) > 0:
			missing := slices.DeleteFunc(slices.Clone(validateScopes), func(scope tokenScope) bool {
				_, granted := mappingEntry(permissions, scope.name)
				return granted != nil
			})
			if len(missing) > 0 {
				child := strings.Repeat(" ", permissions.Content[0].Column-1)
				insertions = append(insertions, insertion{permissionsKey.Line, permissionLines(missing, child, false)})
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
