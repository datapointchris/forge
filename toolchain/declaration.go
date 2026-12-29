package toolchain

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Language is a language's declared versions.
//
// Floor and Toolchain are different questions and both are declared. The floor
// is the manifest's own version directive — a statement about who may consume
// the repo. The toolchain is what the build compiles with. Collapsing them into
// one number is what strands a release: raising a floor above the Go installed
// on a machine makes `go install <tool>@latest` prefer an older release there,
// silently, returning 0 and leaving the old binary in place.
//
// A language declaring only a floor is normal. A toolchain is pinned only where
// the language has a file that separates the two: Go's go.mod toolchain
// directive, and Rust's rust-toolchain.toml channel.
type Language struct {
	Floor     string `json:"floor"`
	Toolchain string `json:"toolchain,omitempty"`
}

// declaration is the on-disk shape of the version file. It differs from the test
// fixture's YAML deliberately: this file is read by several tools and carries its
// reasoning in fields, because JSON holds no comments.
type declaration struct {
	Stamp struct {
		Version int `json:"version"`
	} `json:"stamp"`
	Languages map[string]json.RawMessage `json:"languages"`
	Hooks     struct {
		Pins []Hook `json:"pins"`
	} `json:"hooks"`
	Actions struct {
		Pins []Action `json:"pins"`
	} `json:"actions"`
	Tools struct {
		Pins []Tool `json:"pins"`
	} `json:"tools"`
	PythonTools struct {
		Pins []PythonTool `json:"pins"`
	} `json:"python_tools"`
	Binaries struct {
		Pins []Binary `json:"pins"`
	} `json:"binaries"`
	Schemas struct {
		Pins []Schema `json:"pins"`
	} `json:"schemas"`
	Runners struct {
		Hosted string `json:"hosted"`
		// MacOS is the hosted macOS image a swift component's job runs on.
		MacOS string `json:"macos"`
		// SelfHostedLabels names the runner label vocabulary, relative to the
		// declaration's own directory where the path is not absolute.
		SelfHostedLabels string `json:"self_hosted_labels"`
	} `json:"runners"`
}

// runnerLabelVocabulary is the part of the runner label vocabulary forge reads:
// each label's name. The file holds more, such as what each label promises and
// which sets carry it, for the other tools that read it.
type runnerLabelVocabulary struct {
	Labels []struct {
		Name string `yaml:"name"`
	} `yaml:"labels"`
}

// readRunnerLabels returns the name of each label in the vocabulary at path, in
// the file's order. A file naming no label is refused, because a vocabulary the
// declaration names and that holds nothing would leave every hand-written job
// that asks by label failing jactionlint with no word of why.
func readRunnerLabels(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var vocabulary runnerLabelVocabulary
	if err := yaml.Unmarshal(data, &vocabulary); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	var names []string
	for i, label := range vocabulary.Labels {
		if label.Name == "" {
			return nil, fmt.Errorf("%s: labels[%d] has no name", path, i)
		}
		names = append(names, label.Name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s names no label", path)
	}
	return names, nil
}

// LoadFile reads the declaration at path into the same shape Load produces, so
// every generator consumes one type whichever source answered.
//
// An error leaves path out of its own words. The caller's sentence names the
// file together with what chose it, and a read error's *fs.PathError carries it.
func LoadFile(path string) (*Toolchain, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var d declaration
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("not valid JSON: %w", err)
	}
	if d.Stamp.Version < 1 {
		return nil, fmt.Errorf("stamp.version must be >= 1, got %d", d.Stamp.Version)
	}

	manifest := &Toolchain{
		Version:      d.Stamp.Version,
		Hooks:        d.Hooks.Pins,
		Actions:      d.Actions.Pins,
		Tools:        d.Tools.Pins,
		PythonTools:  d.PythonTools.Pins,
		Binaries:     d.Binaries.Pins,
		Schemas:      d.Schemas.Pins,
		HostedRunner: d.Runners.Hosted,
		MacOSRunner:  d.Runners.MacOS,
		Languages:    map[string]Language{},
	}
	if vocabulary := d.Runners.SelfHostedLabels; vocabulary != "" {
		if !filepath.IsAbs(vocabulary) {
			vocabulary = filepath.Join(filepath.Dir(path), vocabulary)
		}
		labels, err := readRunnerLabels(vocabulary)
		if err != nil {
			// %v keeps the vocabulary's own error out of the chain. A caller
			// reads an *fs.PathError there as the declaration's, and a missing
			// vocabulary would then report a missing declaration.
			return nil, fmt.Errorf("runners.self_hosted_labels: %v", err)
		}
		manifest.SelfHostedLabels = labels
	}

	// Every language entry carries prose alongside its versions, so the two
	// declared fields are read by name rather than by decoding the whole object
	// into a struct that would have to grow a field per explanation.
	for name, raw := range d.Languages {
		var lang Language
		if err := json.Unmarshal(raw, &lang); err != nil {
			// `reason` sits beside the languages as a sibling string rather than
			// as a language, so a value that is not an object is skipped rather
			// than failing the file.
			continue
		}
		if lang.Floor == "" && lang.Toolchain == "" {
			continue
		}
		manifest.Languages[name] = lang
	}

	// Runtimes is what generated CI reads for a `<name>-version:` input. A
	// language's floor is the same number to that consumer, so it is derived
	// here rather than declared twice.
	for name, lang := range manifest.Languages {
		if lang.Floor != "" {
			manifest.Runtimes = append(manifest.Runtimes, Runtime{Name: name, Version: lang.Floor})
		}
	}
	sortRuntimes(manifest.Runtimes)
	if err := manifest.refuseUnusablePins("runners.hosted", "runners.macos"); err != nil {
		return nil, err
	}
	return manifest, nil
}

// LanguageFor returns a language's declared versions, and whether it is managed.
func (t *Toolchain) LanguageFor(name string) (Language, bool) {
	lang, ok := t.Languages[name]
	return lang, ok
}
