package precommit

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// generatedTopLevelKeys are the top-level keys Generate writes. Every other
// top-level key in a config is the repo's, such as pre-commit.ci's `ci:`, whose
// `skip` generated CI reads too.
var generatedTopLevelKeys = map[string]bool{
	"fail_fast":      true,
	"default_stages": true,
	"exclude":        true,
	"repos":          true,
}

// RepoTopLevelKeys is every top-level key of a config that Generate does not
// write, each as the repo wrote it, in the config's order. Generate writes them
// back above `repos:`. It is "" where the config holds none.
//
// The parser places each key, and a key's text runs to the line before the
// next one. A comment or a closing bracket at column zero inside a mapping then
// stays with it, where an indentation reader would end the mapping there.
func RepoTopLevelKeys(config string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(config), &doc); err != nil {
		return "", fmt.Errorf("reading the top-level keys of %s: %w", ConfigPath, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", nil
	}
	pairs := doc.Content[0].Content
	lines := strings.Split(config, "\n")
	var kept []string
	for i := 0; i < len(pairs); i += 2 {
		if generatedTopLevelKeys[pairs[i].Value] {
			continue
		}
		end := len(lines)
		if i+2 < len(pairs) {
			end = pairs[i+2].Line - 1
		}
		kept = append(kept, joinTrimTrailing(lines[pairs[i].Line-1:end]))
	}
	return strings.Join(kept, "\n"), nil
}
