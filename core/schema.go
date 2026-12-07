package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/NovelAI/luns/core/api"
)

// DefaultConfigPath is the luns config path used when Options.ConfigPath is empty.
func DefaultConfigPath() string {
	o := Options{}
	_ = o.setDefaults()
	return o.ConfigPath
}

// LoadConfigFile reads a luns config file without starting a Core. A missing
// file yields the zero config. Frontends use it to read settings needed
// before Core starts, such as env.loadLoginShell.
func LoadConfigFile(path string) (api.Config, error) {
	var cfg api.Config
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	err = yaml.Unmarshal(raw, &cfg)
	return cfg, err
}

// ParseConfig parses and validates the contents of a luns config file with the
// rules core applies when it reloads the file. Frontends that edit the file
// use it to reject an invalid edit before writing it.
func ParseConfig(raw []byte) (api.Config, error) {
	var cfg api.Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return cfg, err
	}
	return cfg, validateConfig(&cfg)
}

// Schema returns a JSON schema for one resource kind, built from the cluster's
// OpenAPI v3 document. The result is {"$ref": "#/definitions/...", "definitions": ...}
// so that schema references resolve within the document. YAML editors use it for
// validation and completion, including for CRDs.
func (c *Core) Schema(ctx context.Context, contextName string, gvr api.GVR) (json.RawMessage, error) {
	ctx = withOp(ctx, "schema")
	cl, err := c.cluster(contextName)
	if err != nil {
		return nil, err
	}
	if _, err := cl.waitResources(ctx); err != nil {
		return nil, err
	}
	kind, ok := cl.resolve(gvr)
	if !ok {
		return nil, &api.Error{Kind: api.ErrNotFound, Message: "unknown resource " + gvr.String()}
	}
	var index struct {
		Paths map[string]struct {
			ServerRelativeURL string `json:"serverRelativeURL"`
		} `json:"paths"`
	}
	if err := cl.getJSON(ctx, "/openapi/v3", nil, &index); err != nil {
		return nil, classify(err)
	}
	key := "api/" + kind.GVR.Version
	if kind.GVR.Group != "" {
		key = "apis/" + kind.GVR.Group + "/" + kind.GVR.Version
	}
	entry, ok := index.Paths[key]
	if !ok {
		return nil, &api.Error{Kind: api.ErrNotFound, Message: "no OpenAPI document for " + key}
	}
	p, q, _ := strings.Cut(entry.ServerRelativeURL, "?")
	query, _ := url.ParseQuery(q)
	resp, err := cl.do(ctx, http.MethodGet, p, query, "application/json", nil)
	if err != nil {
		return nil, classify(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, err
	}
	name := ""
	for n, raw := range doc.Components.Schemas {
		var s struct {
			GVK []struct {
				Group   string `json:"group"`
				Version string `json:"version"`
				Kind    string `json:"kind"`
			} `json:"x-kubernetes-group-version-kind"`
		}
		if json.Unmarshal(raw, &s) != nil {
			continue
		}
		for _, g := range s.GVK {
			if g.Group == kind.GVR.Group && g.Version == kind.GVR.Version && g.Kind == kind.Kind {
				name = n
			}
		}
	}
	if name == "" {
		return nil, &api.Error{Kind: api.ErrNotFound, Message: "no schema for kind " + kind.Kind}
	}
	// YAML language services resolve "#/definitions/...", not OpenAPI's "#/components/schemas/...".
	defs := map[string]json.RawMessage{}
	for n, raw := range doc.Components.Schemas {
		defs[n] = json.RawMessage(strings.ReplaceAll(string(raw), `"#/components/schemas/`, `"#/definitions/`))
	}
	// Servers emit "creationTimestamp: null" in pod templates, so Time accepts null.
	if _, ok := defs[timeSchema]; ok {
		defs[timeSchema] = json.RawMessage(`{"type":["string","null"],"format":"date-time"}`)
	}
	out := map[string]any{
		"$ref":        "#/definitions/" + strings.ReplaceAll(name, "/", "~1"),
		"definitions": defs,
	}
	return json.Marshal(out)
}

const timeSchema = "io.k8s.apimachinery.pkg.apis.meta.v1.Time"
