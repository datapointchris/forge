package precommit

import (
	"slices"

	"gopkg.in/yaml.v3"
)

// Declared is what a config says about where its hooks run, read whole as
// YAML. A repo writes its custom sections by hand, in any layout, so a line
// reader would miss a hook a person laid out another way.
type Declared struct {
	// Hooks is every hook in the config, generated or custom, in the order the
	// config runs them.
	Hooks []DeclaredHook
	// DefaultStages is the config's default_stages, the stages a hook naming
	// none runs at.
	DefaultStages []string
	// CISkip is the config's top-level `ci: skip`, the ids that pre-commit.ci
	// leaves out of CI and that generated CI leaves out the same way.
	CISkip []string
}

// DeclaredHook is one hook as the config names it.
type DeclaredHook struct {
	ID string
	// Stages is empty where the config names none for the hook.
	Stages []string
}

// ReadDeclared reads every hook a config declares. An empty config declares
// none.
func ReadDeclared(config string) (Declared, error) {
	var parsed struct {
		Repos []struct {
			Hooks []struct {
				ID     string   `yaml:"id"`
				Stages []string `yaml:"stages"`
			} `yaml:"hooks"`
		} `yaml:"repos"`
		DefaultStages []string `yaml:"default_stages"`
		CI            struct {
			Skip []string `yaml:"skip"`
		} `yaml:"ci"`
	}
	if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
		return Declared{}, err
	}
	declared := Declared{DefaultStages: parsed.DefaultStages, CISkip: parsed.CI.Skip}
	for _, repo := range parsed.Repos {
		for _, hook := range repo.Hooks {
			declared.Hooks = append(declared.Hooks, DeclaredHook{ID: hook.ID, Stages: hook.Stages})
		}
	}
	return declared, nil
}

// RunsAt reports whether hook runs at stage, as pre-commit decides it: the
// hook's own stages, else the config's default_stages, else every stage.
//
// A remote hook's manifest can name stages the config does not, and only its
// repo says so. forge writes every standard hook's stages into its block, so
// that gap is a custom remote hook's alone.
func (d Declared) RunsAt(hook DeclaredHook, stage string) bool {
	stages := hook.Stages
	if len(stages) == 0 {
		stages = d.DefaultStages
	}
	return len(stages) == 0 || slices.Contains(stages, stage)
}
