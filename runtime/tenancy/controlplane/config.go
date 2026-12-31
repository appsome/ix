package controlplane

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// compileConfigSchema returns the schema that the config of a tenant must fit: the
// one of the manifest, with the version of the document as one more member. A config
// has no settings but those of its schema, so the schema must say
// "additionalProperties": false. A service without a schema has no settings.
func compileConfigSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	schema := map[string]any{}
	if !isNull(raw) {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("controlplane: the config schema of the manifest: %w", err)
		}
		var ok bool
		if schema, ok = doc.(map[string]any); !ok {
			return nil, errors.New("controlplane: the config schema of the manifest must be a JSON object")
		}
	}
	if len(schema) == 0 {
		schema = map[string]any{"type": "object", "additionalProperties": false}
	}
	if open, ok := schema["additionalProperties"].(bool); !ok || open {
		return nil, errors.New(`controlplane: the config schema of the manifest must have "additionalProperties": false`)
	}
	version := map[string]any{"type": "integer", "minimum": 0}
	switch properties := schema["properties"].(type) {
	case nil:
		schema["properties"] = map[string]any{"version": version}
	case map[string]any:
		if _, own := properties["version"]; !own {
			properties["version"] = version
		}
	}

	const location = "urn:tenant-config"
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(location, schema); err != nil {
		return nil, fmt.Errorf("controlplane: the config schema of the manifest: %w", err)
	}
	compiled, err := compiler.Compile(location)
	if err != nil {
		return nil, fmt.Errorf("controlplane: the config schema of the manifest: %w", err)
	}
	return compiled, nil
}

// problemDetail is one setting of a config that is not valid.
type problemDetail struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// configProblems returns every setting of the config that does not fit the schema,
// in the order of their names, and nothing for a config that fits.
func (s *server) configProblems(config json.RawMessage) []problemDetail {
	const field = "config"
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(config))
	if err != nil {
		return []problemDetail{{field, "must be a JSON document"}}
	}
	var invalid *jsonschema.ValidationError
	switch err := s.config.Validate(value); {
	case err == nil:
		return nil
	case !errors.As(err, &invalid):
		return []problemDetail{{field, "does not fit the schema of the tenant config"}}
	}

	var details []problemDetail
	var walk func(unit jsonschema.OutputUnit)
	walk = func(unit jsonschema.OutputUnit) {
		for _, nested := range unit.Errors {
			walk(nested)
		}
		if unit.Error == nil {
			return
		}
		at := field + fieldSuffix(unit.InstanceLocation)
		switch rule := unit.Error.Kind.(type) {
		case *kind.AdditionalProperties:
			for _, name := range rule.Properties {
				details = append(details, problemDetail{at + "." + name, "is not a setting of the tenant config"})
			}
		case *kind.Required:
			for _, name := range rule.Missing {
				details = append(details, problemDetail{at + "." + name, "is required"})
			}
		default:
			details = append(details, problemDetail{at, unit.Error.String()})
		}
	}
	walk(*invalid.DetailedOutput())
	slices.SortFunc(details, func(a, b problemDetail) int {
		return cmp.Or(strings.Compare(a.Field, b.Field), strings.Compare(a.Message, b.Message))
	})
	return slices.Compact(details)
}

// fieldSuffix turns a JSON pointer into what follows the name of a document: "" for
// the document itself, ".a[0].b" for "/a/0/b".
func fieldSuffix(pointer string) string {
	var suffix strings.Builder
	for _, token := range strings.Split(pointer, "/")[1:] {
		if _, err := strconv.ParseUint(token, 10, 64); err == nil {
			suffix.WriteString("[" + token + "]")
			continue
		}
		suffix.WriteString("." + strings.NewReplacer("~1", "/", "~0", "~").Replace(token))
	}
	return suffix.String()
}
