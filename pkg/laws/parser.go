package laws

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"text/template"

	"dario.cat/mergo"
	"github.com/Masterminds/sprig/v3"
	"github.com/goccy/go-yaml"
	"github.com/hmdsefi/gograph"
	"github.com/iggy/govern/pkg/facts"
	"github.com/iggy/govern/pkg/meshdata"
	"github.com/rs/zerolog/log"
)

// Options configures how laws files are rendered.
type Options struct {
	// Mesh is the mesh membership templates see as .mesh. nil means this
	// node has no mesh data: `{{ if .mesh }}` is false and any use of it
	// fails the render.
	Mesh *meshdata.Mesh
}

// dep graph node that represents each law parsed from the laws yaml files
// i.e. each one represents a user, group, file, etc
type LawNode struct {
	Law   Law
	Group string
	Type  string
	Name  string
}

type Root struct {
	Name string
}

// Ensure - just to fulfill the interface
func (r *Root) Ensure(bool) (Result, error) {
	return Result{}, nil
}

// var graph gograph.Graph[*LawNode]

// lawsTopLevelKeys returns the set of YAML keys the Laws struct accepts at the
// top level, derived from the struct's fields (honoring yaml tags). It is the
// source of truth for validating that a laws file's top-level keys actually
// bind to something — an unknown key (e.g. a `links:` left at column 0 instead
// of nested under `files:`) is silently dropped by the unmarshaler otherwise.
func lawsTopLevelKeys() map[string]bool {
	keys := map[string]bool{}
	t := reflect.TypeFor[Laws]()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		// honor an explicit yaml tag (e.g. package_repos, ssh); otherwise the
		// unmarshaler maps the field to its flatcase (lowercased) name.
		if tag := field.Tag.Get("yaml"); tag != "" {
			name := strings.SplitN(tag, ",", 2)[0]
			if name != "" && name != "-" {
				keys[name] = true
				continue
			}
		}
		keys[strings.ToLower(field.Name)] = true
	}
	return keys
}

// MergeLaws - walk a directory of yaml files, render each through the
// text/template + sprig engine (with facts, shared _variables.yaml and mesh
// data in context), resolve any template_path fields into Text, and merge
// everything into a single Laws struct. This is the fully-rendered,
// post-templating view of the configuration before the dependency graph is
// built.
func MergeLaws(path string, opts Options) (*Laws, error) {
	log.Trace().Str("path", path).Msg("merging laws")

	// templates and Ensure both read facts
	facts.Load()

	laws := &Laws{}
	validTopLevelKeys := lawsTopLevelKeys()

	// path may be a directory of laws files or a single file; either way
	// _variables.yaml and relative template_paths resolve against the dir.
	only := ""
	if fi, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("laws path: %w", err)
	} else if !fi.IsDir() {
		path, only = filepath.Dir(path), filepath.Base(path)
	}
	fileSystem := os.DirFS(path)

	// Load shared variables from _variables.yaml if present, and pass into template context
	sharedVars := map[string]interface{}{}
	varsPath := filepath.Join(path, "_variables.yaml")
	if varsData, err := os.ReadFile(varsPath); err == nil {
		if err := yaml.Unmarshal(varsData, &sharedVars); err != nil {
			log.Error().Err(err).Str("path", varsPath).Msg("failed to parse _variables.yaml")
		} else {
			log.Debug().Interface("vars", sharedVars).Msg("loaded shared variables")
		}
	} else {
		log.Debug().Str("path", varsPath).Msg("no _variables.yaml found, skipping shared vars")
	}

	// what every template sees as "."
	data := map[string]interface{}{"facts": facts.Facts, "vars": sharedVars, "mesh": opts.Mesh}

	err := fs.WalkDir(fileSystem,
		".",
		func(walkpath string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			log.Debug().Interface("d", d).Str("path", walkpath).Msg("processing")
			if d.IsDir() {
				return nil
			}
			if only != "" && walkpath != only {
				return nil
			}
			if filepath.Ext(walkpath) != ".yaml" && filepath.Ext(walkpath) != ".yml" {
				return nil
			}
			if filepath.Base(walkpath) == "_variables.yaml" {
				return nil
			}

			loopLaws := &Laws{}

			fi, err := d.Info()
			if err != nil {
				log.Error().Err(err).Str("path", walkpath).Msg("failed to get info for direntry")
			}
			log.Debug().Interface("fileinfo", fi).Interface("sys", fi.Sys()).Msg("")
			lawsFilePath := filepath.Join(path, walkpath)

			// setup templating
			var lawsWr bytes.Buffer
			funcMap := sprig.GenericFuncMap()
			// this is kind of weird, but you can't have / in the template name
			tmpl := template.Must(
				template.New(filepath.Base(walkpath)).
					Funcs(funcMap).
					ParseFiles(lawsFilePath),
			)
			log.Trace().Interface("tmpl", tmpl).Msg("what is tmpl?")
			log.Trace().Interface("tmpls", tmpl.Templates()).Msg("what tmpls?")
			err = tmpl.Execute(&lawsWr, data)
			rendered := lawsWr.Bytes()
			if err != nil {
				log.Error().Err(err).Bytes("rendered", rendered).Msg("failed to execute tmpl")
				return err
			}
			log.Trace().Bytes("rendered", rendered).Msg("")

			err = yaml.Unmarshal(rendered, loopLaws)
			if err != nil {
				log.Warn().Err(err).Str("file", walkpath).Msg("Error loading YAML")
				return err
			}

			// Warn about top-level keys that don't bind to any Laws field. The
			// unmarshaler silently drops unknown keys, so a misindented state
			// key (e.g. `links:` at column 0 instead of under `files:`) would
			// otherwise vanish without a trace.
			var topLevel map[string]interface{}
			if err := yaml.Unmarshal(rendered, &topLevel); err != nil {
				log.Warn().Err(err).Str("file", walkpath).Msg("failed to inspect top-level keys")
			} else {
				for key := range topLevel {
					if !validTopLevelKeys[key] {
						log.Warn().
							Str("file", walkpath).
							Str("key", key).
							Msg("unknown top-level key in laws file; it will be ignored (check indentation / nesting)")
					}
				}
			}

			// Resolve template_path fields into Text so Ensure() can write them
			// without needing access to the laws directory or shared vars.
			for _, ft := range loopLaws.Files.Templates {
				if ft.TemplatePath == "" {
					continue
				}
				if ft.Text != "" {
					return fmt.Errorf("file template %q: both 'text' and 'template_path' are set; use one or the other", ft.Name)
				}
				tmplFilePath := ft.TemplatePath
				if !filepath.IsAbs(tmplFilePath) {
					tmplFilePath = filepath.Join(path, tmplFilePath)
				}
				tmplContent, err := os.ReadFile(tmplFilePath)
				if err != nil {
					log.Error().Err(err).Str("template_path", ft.TemplatePath).Msg("failed to read template_path file")
					return err
				}
				var tmplBuf bytes.Buffer
				tmplFuncMap := sprig.GenericFuncMap()
				t, err := template.New(filepath.Base(tmplFilePath)).Funcs(tmplFuncMap).Parse(string(tmplContent))
				if err != nil {
					log.Error().Err(err).Str("template_path", ft.TemplatePath).Msg("failed to parse template_path file")
					return err
				}
				if err = t.Execute(&tmplBuf, data); err != nil {
					log.Error().Err(err).Str("template_path", ft.TemplatePath).Msg("failed to render template_path file")
					return err
				}
				ft.Text = tmplBuf.String()
				log.Debug().
					Str("name", ft.Name).
					Str("template_path", ft.TemplatePath).
					Msg("resolved template_path into text")
			}

			log.Debug().Interface("loopLaws", loopLaws).Msg("")
			err = mergo.Merge(laws, loopLaws, mergo.WithAppendSlice)
			if err != nil {
				log.Error().Err(err).Msg("failed to mergo")
			}

			log.Trace().Interface("laws", laws).Msg("")

			return nil
		},
	)
	if err != nil {
		log.Error().Msg("")
		return nil, err
	}

	return laws, nil
}

// ID returns the law's dependency reference, "group::type::name".
func (n *LawNode) ID() string {
	return n.Group + "::" + n.Type + "::" + n.Name
}

// parseDepRef splits a "group::type::name" dependency reference. Group and
// type are matched case-insensitively, as is the name (law names are
// lowercased when the graph is built).
func parseDepRef(ref string) (string, error) {
	parts := strings.SplitN(ref, "::", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", fmt.Errorf("invalid dependency reference %q: want group::type::name (e.g. packages::installed::git)", ref)
	}
	return strings.ToLower(ref), nil
}

// ParseFiles - parse a file or directory of yaml files to get the laws.
//
// It returns the laws in dependency order. Laws with no ordering constraint
// between them keep the order in which they were declared (law group, then
// state, then position in the merged files), so applies are deterministic.
func ParseFiles(path string, opts Options) ([]*gograph.Vertex[*LawNode], error) {
	log.Trace().Str("path", path).Msg("parsing files")

	laws, err := MergeLaws(path, opts)
	if err != nil {
		return nil, err
	}
	return buildGraph(laws)
}

// lawDeps holds a law's raw before/after references, read via reflection.
type lawDeps struct {
	vtx           *gograph.Vertex[*LawNode]
	before, after []string
}

// buildGraph turns merged laws into a topologically sorted dependency graph.
func buildGraph(laws *Laws) ([]*gograph.Vertex[*LawNode], error) {
	graph := gograph.New[*LawNode](gograph.Acyclic())
	rootVertex := gograph.NewVertex(&LawNode{&Root{Name: "root"}, "root", "root", "root"})
	graph.AddVertex(rootVertex)

	order := map[*LawNode]int{rootVertex.Label(): 0}
	byID := map[string]*gograph.Vertex[*LawNode]{}
	dupIDs := map[string]bool{}
	var all []lawDeps

	// Add every law as a vertex hanging off the root. Walk order is
	// Laws struct field (users/groups/pkgs/...) -> state field
	// (present/installed/...) -> slice index.
	l1Values := reflect.ValueOf(*laws)
	l1Types := l1Values.Type()
	for i := 0; i < l1Values.NumField(); i++ {
		vGroup := strings.ToLower(l1Types.Field(i).Name)
		l2Values := l1Values.Field(i)
		l2Types := l2Values.Type()
		for j := 0; j < l2Values.NumField(); j++ {
			vType := strings.ToLower(l2Types.Field(j).Name)
			l3Values := l2Values.Field(j)
			for k := 0; k < l3Values.Len(); k++ {
				m := l3Values.Index(k)
				if !m.IsValid() || m.Kind() != reflect.Pointer || m.IsNil() {
					continue
				}
				elem := m.Elem()

				// Set State field for PackageRepo based on lawsType (Present/Absent)
				if vGroup == "packagerepos" {
					if stateField := elem.FieldByName("State"); stateField.IsValid() && stateField.CanSet() {
						stateField.SetString(vType)
					}
				}

				law, ok := m.Interface().(Law)
				if !ok {
					return nil, fmt.Errorf("%s::%s entry %d does not implement Law", vGroup, vType, k)
				}
				node := &LawNode{
					Law:   law,
					Group: vGroup,
					Type:  vType,
					Name:  strings.ToLower(elem.FieldByName("Name").String()),
				}
				vtx := gograph.NewVertex(node)
				if _, err := graph.AddEdge(rootVertex, vtx); err != nil {
					return nil, fmt.Errorf("adding %s to graph: %w", node.ID(), err)
				}
				order[node] = len(order)
				if _, dup := byID[node.ID()]; dup {
					dupIDs[node.ID()] = true
				} else {
					byID[node.ID()] = vtx
				}
				all = append(all, lawDeps{
					vtx:    vtx,
					before: stringSliceField(elem, "Before"),
					after:  stringSliceField(elem, "After"),
				})
			}
		}
	}

	// Wire up dependencies. An edge from -> to means "from runs before to".
	addDep := func(from, to *gograph.Vertex[*LawNode]) error {
		_, err := graph.AddEdge(from, to)
		switch {
		case errors.Is(err, gograph.ErrEdgeAlreadyExists):
		case errors.Is(err, gograph.ErrDAGCycle):
			return fmt.Errorf("dependency cycle: %s -> %s", from.Label().ID(), to.Label().ID())
		case err != nil:
			return fmt.Errorf("adding dependency %s -> %s: %w", from.Label().ID(), to.Label().ID(), err)
		}
		// `to` now runs after something real, so it no longer needs the root edge
		graph.RemoveEdges(graph.GetAllEdges(rootVertex, to)...)
		return nil
	}
	resolve := func(self, kind, ref string) (*gograph.Vertex[*LawNode], error) {
		id, err := parseDepRef(ref)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", self, kind, err)
		}
		dep, ok := byID[id]
		if !ok {
			log.Warn().Str("law", self).Str(kind, ref).Msg("dependency not found; ignoring")
			return nil, nil
		}
		if dupIDs[id] {
			log.Warn().Str("law", self).Str(kind, ref).Msg("dependency name is ambiguous (several laws share it); using the first")
		}
		return dep, nil
	}
	for _, ld := range all {
		self := ld.vtx.Label().ID()
		for _, ref := range ld.after {
			dep, err := resolve(self, "after", ref)
			if err != nil {
				return nil, err
			}
			if dep != nil {
				if err := addDep(dep, ld.vtx); err != nil {
					return nil, err
				}
			}
		}
		for _, ref := range ld.before {
			dep, err := resolve(self, "before", ref)
			if err != nil {
				return nil, err
			}
			if dep != nil {
				if err := addDep(ld.vtx, dep); err != nil {
					return nil, err
				}
			}
		}
	}

	sorted, err := stableTopoSort(graph.GetAllVertices(), order)
	if err != nil {
		return nil, err
	}
	for _, v := range sorted {
		log.Trace().Msg(v.Label().ID())
	}
	return sorted, nil
}

// stableTopoSort is Kahn's algorithm, always picking the ready vertex that was
// declared first. gograph's own TopologySort walks a map, so its output order
// changes from run to run. Vertices are keyed by label because
// Vertex.Neighbors returns copies, not the graph's own vertices.
func stableTopoSort(vertices []*gograph.Vertex[*LawNode], order map[*LawNode]int) ([]*gograph.Vertex[*LawNode], error) {
	byLabel := make(map[*LawNode]*gograph.Vertex[*LawNode], len(vertices))
	inDegree := make(map[*LawNode]int, len(vertices))
	var ready []*LawNode
	for _, v := range vertices {
		byLabel[v.Label()] = v
		inDegree[v.Label()] = v.InDegree()
		if v.InDegree() == 0 {
			ready = append(ready, v.Label())
		}
	}
	byOrder := func(a, b *LawNode) int { return order[a] - order[b] }

	sorted := make([]*gograph.Vertex[*LawNode], 0, len(vertices))
	for len(ready) > 0 {
		slices.SortFunc(ready, byOrder)
		n := ready[0]
		ready = ready[1:]
		v := byLabel[n]
		sorted = append(sorted, v)
		for _, nb := range v.Neighbors() {
			inDegree[nb.Label()]--
			if inDegree[nb.Label()] == 0 {
				ready = append(ready, nb.Label())
			}
		}
	}
	if len(sorted) != len(vertices) {
		return nil, fmt.Errorf("dependency cycle detected")
	}
	return sorted, nil
}

// stringSliceField reads a []string field by name, returning nil if the struct
// has no such field.
func stringSliceField(v reflect.Value, name string) []string {
	f := v.FieldByName(name)
	if !f.IsValid() || f.Kind() != reflect.Slice {
		return nil
	}
	out := make([]string, f.Len())
	for i := range out {
		out[i] = f.Index(i).String()
	}
	return out
}
