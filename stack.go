package main

import (
	"archive/zip"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"
)

// The stacks this hub installs, each a folder under stacks/ with its manifest,
// stack.yaml, and the files the hub writes into its repos.
//
//go:embed all:stacks
var stacksFS embed.FS

// stackInput is one thing a person says about their install.
type stackInput struct {
	Key      string `yaml:"key"`
	Label    string `yaml:"label"`
	Help     string `yaml:"help"`
	Pattern  string `yaml:"pattern"`
	Required bool   `yaml:"required"`
	Kind     string `yaml:"kind"` // text (the default) or bool
	Default  any    `yaml:"default"`
}

type stackSecret struct {
	Name     string `yaml:"name"`
	Piece    string `yaml:"piece"`
	Generate string `yaml:"generate"`
	Show     string `yaml:"show"`
}

type pieceTemplate struct {
	Repo  string            `yaml:"repo"` // owner/name on GitHub, public
	Ref   string            `yaml:"ref"`  // a tag or a commit
	Files map[string]string `yaml:"files"`
	Write []string          `yaml:"write"`
}

type piece struct {
	ID          string        `yaml:"id"`
	OnDemand    bool          `yaml:"onDemand"`
	Template    pieceTemplate `yaml:"template"`
	Repo        newRepo       `yaml:"repo"`
	Product     pieceProduct  `yaml:"product"`
	GameAddress string        `yaml:"gameAddress"`
	Admin       string        `yaml:"admin"`
}

type pieceProduct struct {
	Name string         `yaml:"name"`
	Spec map[string]any `yaml:"spec"`
}

// zones are the names of the piece's zones, in order.
func (pc piece) zones() []string {
	var out []string
	d, _ := pc.Product.Spec["delivery"].(map[string]any)
	zs, _ := d["zones"].([]any)
	for _, z := range zs {
		if m, ok := z.(map[string]any); ok {
			if n, ok := m["name"].(string); ok {
				out = append(out, n)
			}
		}
	}
	return out
}

// zoneEnvFromSpec is the zone's plain variables as the manifest gives them.
func (pc piece) zoneEnvFromSpec(zone string) []envVar {
	d, _ := pc.Product.Spec["delivery"].(map[string]any)
	zs, _ := d["zones"].([]any)
	for _, z := range zs {
		m, _ := z.(map[string]any)
		if m["name"] != zone {
			continue
		}
		var out []envVar
		list, _ := m["env"].([]any)
		for _, e := range list {
			em, _ := e.(map[string]any)
			name, _ := em["name"].(string)
			out = append(out, envVar{Name: name, Value: fmt.Sprint(em["value"])})
		}
		return out
	}
	return nil
}

// stack is a manifest as written, before it is rendered for one install.
type stack struct {
	Name    string        `yaml:"name"`
	Title   string        `yaml:"title"`
	Version int           `yaml:"version"`
	Summary string        `yaml:"summary"`
	Inputs  []stackInput  `yaml:"inputs"`
	Secrets []stackSecret `yaml:"secrets"`
	Pieces  []piece       `yaml:"pieces"`

	raw string // the template
}

// rendered is a stack for one install: its pieces with every name and value.
type rendered struct {
	stack
	Values map[string]any
}

func (r rendered) piece(id string) (piece, bool) {
	for _, pc := range r.Pieces {
		if pc.ID == id {
			return pc, true
		}
	}
	return piece{}, false
}

func loadStack(name string) (*stack, error) {
	raw, err := fs.ReadFile(stacksFS, path.Join("stacks", name, "stack.yaml"))
	if err != nil {
		return nil, fmt.Errorf("no stack %q", name)
	}
	// The inputs are read from the template rendered with placeholder values,
	// which are valid for every pattern only as far as the YAML's shape goes.
	r, err := renderStack(string(raw), map[string]any{"Name": "x", "Title": "x", "Operators": "x", "Network": false, "Bedrock": false, "Public": true, "Org": "x", "Owner": "x", "HubURL": "https://x"})
	if err != nil {
		return nil, err
	}
	s := r.stack
	s.raw = string(raw)
	return &s, nil
}

var stackFuncs = template.FuncMap{
	// q quotes a value as a YAML string: JSON's quoting is YAML's.
	"q": func(v any) string {
		b, _ := json.Marshal(fmt.Sprint(v))
		return string(b)
	},
}

func renderStack(raw string, values map[string]any) (rendered, error) {
	t, err := template.New("stack").Funcs(stackFuncs).Option("missingkey=error").Parse(raw)
	if err != nil {
		return rendered{}, err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, values); err != nil {
		return rendered{}, err
	}
	var s stack
	if err := yaml.Unmarshal(b.Bytes(), &s); err != nil {
		return rendered{}, fmt.Errorf("the rendered stack is not YAML: %w", err)
	}
	return rendered{stack: s, Values: values}, nil
}

// inputsKey turns an input's key into the template's field: name is .Name.
func inputsKey(k string) string { return strings.ToUpper(k[:1]) + k[1:] }

// values checks a person's answers against the stack's inputs and returns
// the template's values. Text is trimmed; a bool is "on", "true" or "1".
func (s *stack) values(form map[string]string) (map[string]any, error) {
	out := map[string]any{}
	for _, in := range s.Inputs {
		v := strings.TrimSpace(form[in.Key])
		if in.Kind == "bool" {
			b := v == "on" || v == "true" || v == "1"
			if _, given := form[in.Key]; !given {
				b, _ = in.Default.(bool)
			}
			out[inputsKey(in.Key)] = b
			continue
		}
		if v == "" && in.Required {
			return nil, fmt.Errorf("%s is needed", in.Label)
		}
		if in.Pattern != "" && v != "" && !regexp.MustCompile(in.Pattern).MatchString(v) {
			return nil, fmt.Errorf("%s: %s", in.Label, strings.TrimSpace(in.Help))
		}
		out[inputsKey(in.Key)] = v
	}
	return out, nil
}

func (s *stack) render(values map[string]any) (rendered, error) {
	return renderStack(s.raw, values)
}

// templateZip is the zip a piece's repo starts from: the template repo at its
// ref as GitHub serves it, or, with files, only those files at their new
// paths, and the files the hub writes for the piece.
func templateZip(ctx context.Context, hc *http.Client, r rendered, pc piece) ([]byte, error) {
	src, err := fetchZip(ctx, hc, pc.Template.Repo, pc.Template.Ref)
	if err != nil {
		return nil, err
	}
	if len(pc.Template.Files) == 0 && len(pc.Template.Write) == 0 {
		return src, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(src), int64(len(src)))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	found := map[string]bool{}
	for _, f := range zr.File {
		// GitHub's zip holds one top folder, <repo>-<ref>/.
		_, rel, ok := strings.Cut(f.Name, "/")
		to, want := pc.Template.Files[rel]
		if !ok || !want || f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(io.LimitReader(rc, 25<<20))
		rc.Close()
		if err != nil {
			return nil, err
		}
		if err := addZip(zw, to, b); err != nil {
			return nil, err
		}
		found[rel] = true
	}
	for from := range pc.Template.Files {
		if !found[from] {
			return nil, fmt.Errorf("%s@%s has no %s", pc.Template.Repo, pc.Template.Ref, from)
		}
	}
	for _, name := range pc.Template.Write {
		b, err := writeFile(r, pc, name)
		if err != nil {
			return nil, err
		}
		if err := addZip(zw, name, b); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func addZip(zw *zip.Writer, name string, b []byte) error {
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Unix(0, 0).UTC()})
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// writeFile renders stacks/<stack>/<piece>/<name> with the install's values.
func writeFile(r rendered, pc piece, name string) ([]byte, error) {
	raw, err := fs.ReadFile(stacksFS, path.Join("stacks", r.Name, pc.ID, name))
	if err != nil {
		return nil, fmt.Errorf("the stack writes %s, which it does not have: %w", name, err)
	}
	t, err := template.New(name).Funcs(stackFuncs).Option("missingkey=error").Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	vals := map[string]any{}
	for k, v := range r.Values {
		vals[k] = v
	}
	vals["Repo"] = pc.Repo.Name
	vals["Product"] = pc.Product.Name
	err = t.Execute(&b, vals)
	return b.Bytes(), err
}

// codeload is where GitHub serves a public repo's zip at a ref; a test points
// it elsewhere.
var codeload = "https://codeload.github.com"

var refPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,100}$`)
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

func fetchZip(ctx context.Context, hc *http.Client, repo, ref string) ([]byte, error) {
	if !repoPattern.MatchString(repo) || !refPattern.MatchString(ref) || strings.Contains(ref, "..") {
		return nil, fmt.Errorf("template %s@%s is not a GitHub repo and ref", repo, ref)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", codeload+"/"+repo+"/zip/"+ref, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "worldkeep")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("template %s@%s: GitHub answered %d", repo, ref, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 90<<20+1))
	if err != nil {
		return nil, err
	}
	if len(b) > 90<<20 {
		return nil, fmt.Errorf("template %s@%s is over 90 MB, the most a starter takes", repo, ref)
	}
	return b, nil
}
