package localembed

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Model is one embedding model this package knows how to fetch and run.
type Model struct {
	Name      string
	Alias     string // a shorter name to type
	Summary   string
	Languages string
	License   string
	Repo      string // on Hugging Face
	Revision  string // the commit its files are taken from
	Dim       int
	Files     []File

	// A question and the text that answers it are different things to a
	// retrieval model, and some are trained to be told which one they read.
	queryPrefix, textPrefix string
	meanPooling             bool // average every token's row, rather than take the first
	lowerCase               bool

	// The cosines below which a memory and a knowledge chunk are no answer.
	memoryFloor, knowledgeFloor float64
}

// File is one file of a model, pinned by its hash.
type File struct {
	Name   string
	Size   int64
	SHA256 string
}

// Size is how much a model takes to download and to keep.
func (m Model) Size() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// Find returns the model of that name or alias.
func Find(name string) (Model, bool) {
	for _, m := range Models() {
		if strings.EqualFold(m.Name, name) || strings.EqualFold(m.Alias, name) {
			return m, true
		}
	}
	return Model{}, false
}

// urlScheme begins the name a brain records for a model of this package.
const urlScheme = "local://"

// URL names the model and the exact revision of it.
func (m Model) URL() string { return urlScheme + m.Name + "@" + m.Revision }

// FromURL returns the model a URL names. Another revision than the one this
// program knows is an error: its vectors would not be the same.
func FromURL(url string) (Model, error) {
	name, ok := strings.CutPrefix(url, urlScheme)
	if !ok {
		return Model{}, fmt.Errorf("%q is not a built-in model", url)
	}
	name, revision, _ := strings.Cut(name, "@")
	m, ok := Find(name)
	if !ok {
		return Model{}, fmt.Errorf("this version of CortexDB has no model %q", name)
	}
	if revision != "" && revision != m.Revision {
		return Model{}, fmt.Errorf("this version of CortexDB has another revision of %s; run `cortexdb model use %s` to move the brain to it", m.Name, m.Name)
	}
	return m, nil
}

// Dir is the folder models are installed in: CORTEXDB_MODELS_DIR, or
// ~/.cortexdb/models.
func Dir() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("CORTEXDB_MODELS_DIR")); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cortexdb", "models"), nil
}

func (m Model) dir() (string, error) {
	root, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, m.Name), nil
}

// Installed reports whether every file of the model is in place. Their hashes
// were checked when they were put there; this looks at their sizes.
func (m Model) Installed() bool {
	dir, err := m.dir()
	if err != nil {
		return false
	}
	return m.missing(dir) == ""
}

func (m Model) missing(dir string) string {
	for _, f := range m.Files {
		st, err := os.Stat(filepath.Join(dir, f.Name))
		if err != nil || st.Size() != f.Size {
			return f.Name
		}
	}
	return ""
}
